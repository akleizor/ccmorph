package agentproxy

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/budget"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// rigProofHeader marks a request as one a rig's own client sent. newEdgeRig's
// client stamps every request with it and the proxy forwards it untouched, so
// a capture that carries the rig's proof is the test's own; anything else is a
// stranger on the listener and must never be read as the test's request.
const rigProofHeader = "X-Ccmorph-Test-Rig"

// got is one request a stub endpoint received, with the sender's peer address
// and proof: attributed is whether this rig sent it.
type got struct {
	path, query, auth, key, beta, session, agent, encoding string
	raw                                                    []byte
	body                                                   map[string]any
	peer                                                   string // r.RemoteAddr of the sender
	proof                                                  string // the sender's rigProofHeader, "" for a stranger
	attributed                                             bool   // the proof is this rig's own
}

// strangerLog keeps the requests a stub received that this rig did not send.
// A stranger never enters the capture queue — a queue it filled would block
// the rig's own request before its response — and the log is an unbounded
// slice under a mutex, so the handler never blocks either. wake tells a
// waiting expect or quiet that a stranger has arrived.
type strangerLog struct {
	mu   sync.Mutex
	seen []got
	wake chan struct{}
}

func newStrangerLog() *strangerLog { return &strangerLog{wake: make(chan struct{}, 1)} }

func (l *strangerLog) add(g got) {
	l.mu.Lock()
	l.seen = append(l.seen, g)
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *strangerLog) first() (got, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seen) == 0 {
		return got{}, false
	}
	return l.seen[0], true
}

func stub(t *testing.T, tlsServer bool, org, proof string) (*httptest.Server, chan got, *strangerLog) {
	t.Helper()
	ch := make(chan got, 16)
	strangers := newStrangerLog()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		sent := r.Header.Get(rigProofHeader)
		g := got{
			path: r.URL.Path, query: r.URL.RawQuery, auth: r.Header.Get("Authorization"), key: r.Header.Get("X-Api-Key"),
			beta: r.Header.Get("Anthropic-Beta"), session: r.Header.Get(SessionHeader), agent: r.Header.Get(AgentHeader),
			encoding: r.Header.Get("Content-Encoding"), raw: raw, body: body,
			peer: r.RemoteAddr, proof: sent, attributed: proof != "" && sent == proof,
		}
		if !g.attributed {
			strangers.add(g)
			http.Error(w, "agentproxy rig: this request is not this rig's", http.StatusForbidden)
			return
		}
		ch <- g
		if org != "" {
			w.Header().Set("anthropic-organization-id", org)
		}
		io.WriteString(w, "ok")
	})
	var s *httptest.Server
	if tlsServer {
		s = httptest.NewTLSServer(h)
	} else {
		s = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s, ch, strangers
}

type edgeRig struct {
	p         *Proxy
	e         *Edge
	client    *http.Client
	bridge    string
	first     chan got // api.anthropic.com: the account
	route     chan got // the edge's route
	other     chan got // a profile brought up beside it
	otherU    string
	firstSrv  *httptest.Server          // the account's endpoint, for a test that posts a stranger to it
	proof     string                    // the per-rig proof every request this rig sends carries
	strangers map[chan got]*strangerLog // what each capture channel's listener refused
	log       *syncBuf
	ca        *CA
	lastBody  []byte
}

func newEdgeRig(t *testing.T, mutate func(*Edge, *edgeRig)) *edgeRig {
	t.Helper()
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	nonce := make([]byte, 18)
	rand.Read(nonce)
	proof := base64.RawURLEncoding.EncodeToString(nonce)
	first, firstCh, firstStrangers := stub(t, true, "org-1", proof)
	route, routeCh, routeStrangers := stub(t, false, "", proof)
	other, otherCh, otherStrangers := stub(t, false, "", proof)
	fu, _ := url.Parse(first.URL)
	old := firstParty
	firstParty = fu
	t.Cleanup(func() { firstParty = old })
	ca, err := LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	ru, _ := url.Parse(route.URL)
	rig := &edgeRig{bridge: t.TempDir(), first: firstCh, route: routeCh, other: otherCh, otherU: other.URL,
		firstSrv: first, proof: proof, log: &syncBuf{}, ca: ca,
		strangers: map[chan got]*strangerLog{firstCh: firstStrangers, routeCh: routeStrangers, otherCh: otherStrangers}}
	rig.e = NewEdge(&Edge{Upstream: ru, Key: "route-key", Tiers: map[string]string{"opus": "route-opus", "fable": "gpt-6-astra"},
		Inference: filepath.Join(rig.bridge, "inference"), Log: rig.log})
	if mutate != nil {
		mutate(rig.e, rig)
	}
	write(t, rig.e.Inference, []byte("route\n"))
	up := x509.NewCertPool()
	up.AddCert(first.Certificate())
	rig.p, err = Start(ca, Options{Edge: rig.e, Dir: rig.e.AgentsDir(), TLS: &tls.Config{RootCAs: up}, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rig.p.Close)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.PEM)
	proxyURL, _ := url.Parse("http://127.0.0.1:" + itoa(rig.p.Port()))
	rig.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: pool}}}
	return rig
}

func (r *edgeRig) word(t *testing.T, w string) { t.Helper(); write(t, r.e.Inference, []byte(w+"\n")) }

// post is one turn as Claude Code sends it: the session's own credential, the
// header naming its session (and agent), the first message carrying the prompt.
func (r *edgeRig) post(t *testing.T, path, session, agent, model, prompt string) (int, http.Header) {
	t.Helper()
	body := `{"model":"` + model + `","thinking":{"display":"updates"},"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2; cch=abc;","cache_control":{"type":"ephemeral","scope":"global"}}],` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>x</system-reminder>"},{"type":"text","text":` + quote(prompt) + `}]}]}`
	return r.send(t, path, session, agent, []byte(body), nil)
}

func (r *edgeRig) send(t *testing.T, path, session, agent string, body []byte, extra map[string]string) (int, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("POST", "https://api.anthropic.com"+path, bytes.NewReader(body))
	req.Header.Set(rigProofHeader, r.proof)
	req.Header.Set("Authorization", "Bearer ACCOUNT-SECRET")
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20,fine-grained-tool-streaming-2025-05-14")
	if session != "" {
		req.Header.Set(SessionHeader, session)
	}
	if agent != "" {
		req.Header.Set(AgentHeader, agent)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.lastBody, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header
}

// stranger is the failure a rig test reads instead of a capture it did not
// send: the request's full bytes and peer, its cause, and the fix. A body that
// happens to look like the test's is not evidence enough to read as its own.
func (r *edgeRig) stranger(what string, g got) string {
	return fmt.Sprintf("%s received a request this rig never sent: peer %s, path %s, %d bytes, proof %q: %q. "+
		"Cause: a client this rig never started reached its loopback listener (a sibling test or a process handed a recycled port). "+
		"Fix: every rig request carries the rig's own %s proof and the listener is bound to a port the rig alone holds; never assert on a body the test did not send.",
		what, g.peer, g.path, len(g.raw), g.proof, g.raw, rigProofHeader)
}

// refuseStranger fails the test when ch's listener logged a request this rig
// did not send; it reports nothing and returns false when none has.
func (r *edgeRig) refuseStranger(t testing.TB, ch chan got, what string) bool {
	log := r.strangers[ch]
	if log == nil {
		return false
	}
	g, ok := log.first()
	if !ok {
		return false
	}
	t.Fatalf("%s", r.stranger(what, g))
	return true
}

func (r *edgeRig) expect(t testing.TB, ch chan got, what string) got {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if r.refuseStranger(t, ch, what) {
			return got{}
		}
		var wake <-chan struct{}
		if log := r.strangers[ch]; log != nil {
			wake = log.wake
		}
		select {
		case g := <-ch:
			if r.refuseStranger(t, ch, what) {
				return got{}
			}
			return g
		case <-wake:
			// a stranger arrived: read the log at the top
		case <-deadline:
			t.Fatalf("%s never received the request", what)
			return got{}
		}
	}
}

func (r *edgeRig) quiet(t testing.TB, ch chan got, what string) {
	t.Helper()
	if r.refuseStranger(t, ch, what) {
		return
	}
	select {
	case g := <-ch:
		t.Fatalf("%s received a request: %+v", what, g)
	default:
	}
}

// rigAssertPanic is what failureTB's Fatalf throws, so a test can read a rig
// assert's failure without a second test function.
type rigAssertPanic struct{}

// failureTB records an assert's failure instead of ending the test.
type failureTB struct {
	testing.TB
	failed string
}

func (f *failureTB) Helper() {}

func (f *failureTB) Fatalf(format string, args ...any) {
	f.failed = fmt.Sprintf(format, args...)
	panic(rigAssertPanic{})
}

// rigFailure runs a rig assert on a T that records the failure instead of
// ending the test, and returns what it said ("" when it did not fail).
func rigFailure(t *testing.T, call func(testing.TB)) string {
	t.Helper()
	caught := &failureTB{TB: t}
	func() {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(rigAssertPanic); !ok {
					panic(p)
				}
			}
		}()
		call(caught)
	}()
	return caught.failed
}

// strangerRequest posts body to the rig's account listener directly, without
// the rig's proof: a request the test never sent.
func strangerRequest(t *testing.T, r *edgeRig, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", r.firstSrv.URL+"/v1/messages", strings.NewReader(body))
	resp, err := r.firstSrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

// A request this rig did not send never comes back from expect or quiet as
// the test's request: the listener refuses it, and both fail with its full
// bytes and peer, naming cause and fix. On the old rig the stranger entered
// the capture queue and was handed back as the test's own.
func TestARigRefusesARequestItDidNotSend(t *testing.T) {
	r := newEdgeRig(t, nil)
	const foreign = `{"model":"a body this test never sent"}`
	for name, assert := range map[string]func(testing.TB){
		"expect": func(tb testing.TB) { r.expect(tb, r.first, "the account") },
		"quiet":  func(tb testing.TB) { r.quiet(tb, r.first, "the account") },
	} {
		if resp := strangerRequest(t, r, foreign); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: a stranger was answered %d, want the rig to refuse it", name, resp.StatusCode)
		}
		failed := rigFailure(t, assert)
		if failed == "" {
			t.Fatalf("%s handed back a request this test never sent", name)
		}
		for _, want := range []string{"a body this test never sent", "127.0.0.1:", "never sent", "Cause:", "Fix:", rigProofHeader} {
			if !strings.Contains(failed, want) {
				t.Fatalf("%s's stranger failure does not name %q: %s", name, want, failed)
			}
		}
	}
}

// Strangers never touch the capture queue: a flood more than twice its buffer
// leaves the rig's own request answered and captured, and expect names the
// first stranger instead of blocking behind a full queue.
func TestAStrangerFloodNeverBlocksTheRigsOwnRequest(t *testing.T) {
	r := newEdgeRig(t, nil)
	for i := 0; i < 32; i++ {
		strangerRequest(t, r, `{"model":"a flood this test never sent"}`)
	}
	r.word(t, "account")
	if code, _ := r.post(t, msgs, "s1", "", "claude-opus-5-5", "mine"); code != 200 {
		t.Fatalf("the rig's own request was answered %d", code)
	}
	failed := rigFailure(t, func(tb testing.TB) { r.expect(tb, r.first, "the account") })
	if failed == "" || !strings.Contains(failed, "never sent") {
		t.Fatalf("expect did not name the stranger: %q", failed)
	}
	select {
	case g := <-r.first:
		if !g.attributed || !strings.Contains(string(g.raw), `"mine"`) {
			t.Fatalf("the rig's own request was not captured as its own: %+v", g)
		}
	default:
		t.Fatal("the rig's own request never reached the capture queue")
	}
}

const msgs = "/v1/messages?beta=true"

// test_the_account_word_marks_what_it_leaves_first_party, test_account_credential_never_reaches_the_route
func TestTheAccountWordLeavesTheCallOnTheAccountAndTheRouteWordNeverCarriesIt(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.word(t, "account")
	if code, _ := r.post(t, msgs, "s1", "", "claude-opus-5-5", "hi"); code != 200 {
		t.Fatal(code)
	}
	g := r.expect(t, r.first, "the account")
	if g.auth != "Bearer ACCOUNT-SECRET" || !strings.Contains(g.beta, "oauth-") || g.path != "/v1/messages" || g.query != "beta=true" {
		t.Fatalf("the account's call changed: %+v", g)
	}
	if g.body["thinking"].(map[string]any)["display"] != "updates" { // untouched but for its model
		t.Fatalf("an account body was made portable: %v", g.body)
	}
	r.quiet(t, r.route, "the route")

	r.word(t, "route")
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "hi")
	g = r.expect(t, r.route, "the route")
	if strings.Contains(g.auth+g.key+g.beta, "ACCOUNT-SECRET") || strings.Contains(g.beta, "oauth") {
		t.Fatalf("the account's credential reached the route: %+v", g)
	}
	if g.key != "route-key" || g.auth != "Bearer route-key" || g.beta != "fine-grained-tool-streaming-2025-05-14" {
		t.Fatalf("route credential: %+v", g)
	}
	if g.path != "/v1/messages" || g.query != "beta=true" || g.body["model"] != "route-opus" || g.body["thinking"].(map[string]any)["display"] != "summarized" {
		t.Fatalf("routed body or path: %+v", g)
	}
	r.quiet(t, r.first, "the account")
}

// test_a_session_word_overrides_the_shared_switch_for_its_own_requests
func TestASessionWordOverridesTheSharedSwitch(t *testing.T) {
	r := newEdgeRig(t, nil)
	os.MkdirAll(filepath.Join(r.bridge, "sessions"), 0o700)
	write(t, filepath.Join(r.bridge, "sessions", "cse_mine"), []byte("account\n"))
	r.post(t, msgs, headerID("cse_mine"), "", "claude-opus-5-5", "x")
	r.expect(t, r.first, "its own word's account")
	r.post(t, msgs, headerID("cse_other"), "", "claude-opus-5-5", "x")
	r.expect(t, r.route, "the shared route")
	r.post(t, msgs, "", "", "claude-opus-5-5", "x") // no session: the shared switch
	r.expect(t, r.route, "the shared route")
	r.post(t, msgs, "../inference", "", "claude-opus-5-5", "x") // not an id: the shared switch
	r.expect(t, r.route, "the shared route")
	if !strings.Contains(r.log.String(), "account   POST /v1/messages (session)") {
		t.Fatalf("the log does not say whose word it was:\n%s", r.log)
	}
}

// test_a_switch_word_moves_the_turn_only_where_a_profile_was_brought_up
func TestASwitchWordMovesTheTurnOnlyWhereAProfileWasBroughtUp(t *testing.T) {
	r := newEdgeRig(t, func(e *Edge, _ *edgeRig) { e.Tiers = map[string]string{"sonnet": "boot-route-sonnet"} })
	r.word(t, "gw")
	r.post(t, msgs, "s1", "", "sonnet", "x") // never brought up: the route, with a reason
	g := r.expect(t, r.route, "the route")
	if g.body["model"] != "boot-route-sonnet" || !strings.Contains(r.log.String(), "has no endpoint in this proxy") {
		t.Fatalf("%+v\n%s", g, r.log)
	}
	h, _ := json.Marshal(map[string]any{"upstream": r.otherU, "key": "gw-key", "tiers": map[string]string{"sonnet": "claude-sonnet-5-5"}})
	write(t, filepath.Join(r.bridge, "switch-gw.json"), h)
	r.post(t, msgs, "s1", "", "sonnet", "x") // brought up: the turn moves
	g = r.expect(t, r.other, "the brought up profile")
	if g.key != "gw-key" || g.body["model"] != "claude-sonnet-5-5" {
		t.Fatalf("%+v", g)
	}
	none(t, r.bridge, "switch-*")
	if !strings.Contains(r.log.String(), "route     POST /v1/messages via gw") ||
		!strings.Contains(r.log.String(), "asked=gw served-by=127.0.0.1:") {
		t.Fatalf("the reply line:\n%s", r.log)
	}
	r.quiet(t, r.route, "the route")
}

// test_every_session_turn_answers_which_upstream_served_it, end to end: an
// account word answered by the account, a pick the proxy cannot serve a miss.
func TestTheReplyLineAnswersRequestedVersusServed(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	r.expect(t, r.route, "the route")
	r.word(t, "account")
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	r.expect(t, r.first, "the account")
	r.word(t, "ds") // a pick no proxy holds an endpoint for
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	r.expect(t, r.route, "the route")
	var replies []string
	for _, ln := range strings.Split(r.log.String(), "\n") {
		if strings.Contains(ln, "served-by=") {
			replies = append(replies, ln)
		}
	}
	if len(replies) != 3 {
		t.Fatalf("every turn and only the turns:\n%s", r.log)
	}
	for i, want := range []string{"route     <- 200 /v1/messages asked=route served-by=127.0.0.1:", "account   <- 200 /v1/messages asked=account served-by=ANTHROPIC", "miss      <- 200 /v1/messages asked=ds via=route served-by=127.0.0.1:"} {
		if !strings.Contains(replies[i], want) {
			t.Errorf("reply %d: %q lacks %q", i, replies[i], want)
		}
	}
}

// An account turn names the account's own model for a tier the route pinned.
func TestAnAccountTurnReadsARoutePinnedTierBackToTheAccountsModel(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.word(t, "account")
	write(t, filepath.Join(r.bridge, "account-tiers.json"), []byte(`{"fable":"claude-fable-5-2"}`))
	r.post(t, msgs, "s1", "", "gpt-6-astra", "x")
	if g := r.expect(t, r.first, "the account"); g.body["model"] != "claude-fable-5-2" {
		t.Fatalf("%v", g.body)
	}
	r.post(t, msgs, "s1", "", "claude-sonnet-5-5", "x") // a model the phone picked stays
	if g := r.expect(t, r.first, "the account"); g.body["model"] != "claude-sonnet-5-5" {
		t.Fatalf("%v", g.body)
	}
}

// Cross-profile subagents (test_a_picked_subagent_is_served_by_its_pick_through_a_real_proxy and
// test_a_picked_subagent_is_parked_then_sent_to_its_pick): the main thread keeps
// the account's word while a picked subagent reaches the route on its key and
// the pick's model; a later turn is bound; another agent, another session's agent
// and a same-session fan-out never take the pick.
func TestAPickedSubagentIsServedByItsPick(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.word(t, "account")
	marked := stagePick(t, r.e.AgentsDir(), "s1", "Fix parse()", Pick{Word: "route", Model: "kimi-k3"})
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "Fix parse()") // the main thread: its word, never the pick
	if g := r.expect(t, r.first, "the account"); g.body["model"] != "claude-opus-5-5" {
		t.Fatal(g.body)
	}
	r.post(t, msgs, "s2", "b1", "claude-opus-5-5", "Fix parse()") // another session's agent: never the pick
	r.expect(t, r.first, "the account")
	r.post(t, msgs, "s1", "a1", "claude-opus-5-5", marked) // the subagent: claimed, routed
	g := r.expect(t, r.route, "the route")
	if g.key != "route-key" || g.body["model"] != "kimi-k3" || strings.Contains(g.auth, "ACCOUNT") {
		t.Fatalf("%+v", g)
	}
	r.post(t, msgs, "s1", "a3", "claude-opus-5-5", "Fix parse()") // same-session fan-out: the pick is gone
	r.expect(t, r.first, "the account")
	r.post(t, msgs, "s1", "a1", "claude-opus-5-5", "go on") // its later turn: bound
	if g := r.expect(t, r.route, "the route"); g.body["model"] != "kimi-k3" {
		t.Fatal(g.body)
	}
	r.post(t, msgs, "s1", "a2", "claude-opus-5-5", "unrelated") // no pick waits
	r.expect(t, r.first, "the account")
	r.post(t, msgs, "s1", "a1", "claude-opus-5-5", "a resumed turn") // still bound after a stop
	r.expect(t, r.route, "the route")
	if _, err := os.Stat(r.e.AgentsDir()); err != nil {
		t.Fatal("the router's folder is gone")
	}
}

func TestStrictEdgePickNeverFallsBackToBaseRoute(t *testing.T) {
	r := newEdgeRig(t, nil)
	r.word(t, "route")
	marked := stagePick(t, r.e.AgentsDir(), "s1", "Strict task", Pick{Word: "missing-gw", Model: "gemini-4-carbon", Strict: true})
	code, _ := r.post(t, msgs, "s1", "strict-edge-1", "claude-opus-5-5", marked)
	if code != http.StatusBadGateway {
		t.Fatalf("strict pick with missing endpoint answered %d, want 502", code)
	}
	r.quiet(t, r.route, "base route must not receive a strict pick whose target is missing")
	r.quiet(t, r.first, "first party must not receive a strict pick")
}

// test_dead_route_fails_closed_and_key_file_is_consumed: a dead route is an
// error, never a fallback to the subscription.
func TestADeadRouteFailsClosed(t *testing.T) {
	r := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		ln, _ := net.Listen("tcp4", "127.0.0.1:0")
		e.Upstream, _ = url.Parse("http://" + ln.Addr().String())
		ln.Close()
	})
	code, hdr := r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	if code != http.StatusBadGateway || hdr.Get("anthropic-organization-id") != "" {
		t.Fatalf("a dead route answered %d %v", code, hdr)
	}
	r.quiet(t, r.first, "the account")
}

// test_launcher_proxy_never_falls_back_to_anthropic: whatever the decision
// holds, an inference request addressed to Anthropic goes only under the account word.
func TestNothingReachesAnthropicWithoutTheAccountWord(t *testing.T) {
	r := newEdgeRig(t, nil)
	for name, up := range map[string]string{
		"the route is Anthropic's own address": firstParty.String(),
		"the route is not an http(s) URL":      "file:///etc/passwd",
	} {
		r.e.Upstream, _ = url.Parse(up)
		if code, _ := r.post(t, msgs, "s1", "", "claude-opus-5-5", "x"); code != http.StatusBadGateway {
			t.Errorf("%s: answered %d", name, code)
		}
		r.quiet(t, r.first, "Anthropic ("+name+")")
	}
	r.word(t, "account")
	if code, _ := r.post(t, msgs, "s1", "", "claude-opus-5-5", "x"); code != 200 {
		t.Fatalf("the account word answered %d", code)
	}
	r.expect(t, r.first, "the account")
}

// Non-inference traffic (bridge, OAuth, telemetry) reaches Anthropic untouched.
func TestEverythingElseReachesAnthropicUntouched(t *testing.T) {
	r := newEdgeRig(t, nil)
	body := `{"a":1}`
	r.send(t, "/v1/code/sessions/cse_1/worker/heartbeat", "s1", "", []byte(body), nil)
	g := r.expect(t, r.first, "Anthropic")
	if string(g.raw) != body || g.auth != "Bearer ACCOUNT-SECRET" {
		t.Fatalf("%+v", g)
	}
	r.quiet(t, r.route, "the route")
	if !strings.Contains(r.log.String(), "anthropic POST "+firstParty.Hostname()+"/v1/code/sessions/cse_1/worker/heartbeat") {
		t.Fatal(r.log)
	}
}

// signatureSurvived reports whether the parsed upload still carries a
// thinking signature. It walks the document instead of searching the bytes:
// the kept tool output is random base64 and can spell any run of the
// signature's letter — the old 4-run probe fired once in ~4 200 runs (#1154),
// and even 64 S's are just the bytes 49 24 92 repeated — so the body is read
// as it is, never grepped.
func signatureSurvived(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if k == "signature" {
				if s, ok := e.(string); ok {
					if s != "" {
						return true
					}
				} else if e != nil {
					return true
				}
			}
			if signatureSurvived(e) {
				return true
			}
		}
	case []any:
		for _, e := range t {
			if signatureSurvived(e) {
				return true
			}
		}
	}
	return false
}

// unslimmed is why raw is not this test's slimmed event upload, "" when it is:
// over half the sent body, not JSON at all (a request this test did not send),
// or a thinking signature the slim did not empty.
func unslimmed(raw []byte, sent int, body map[string]any) string {
	switch {
	case len(raw) >= sent/2:
		return fmt.Sprintf("%d of %d bytes: the cut did not happen", len(raw), sent)
	case body == nil:
		return "not JSON: a request this test did not send"
	case signatureSurvived(body):
		return "the thinking signature survived"
	}
	return ""
}

// The phone's event uploads are lightened; the model's own transcript never is.
func TestEventUploadsAreSlimmedOnTheWay(t *testing.T) {
	r := newEdgeRig(t, nil)
	noise := make([]byte, textMax*3)
	rand.Read(noise)
	long := base64.StdEncoding.EncodeToString(noise) // tool output that compresses as little as real output
	body := `{"events":[{"payload":{"type":"assistant","message":{"content":[{"type":"thinking","signature":"` + strings.Repeat("S", 900) + `"}]}}},` +
		`{"payload":{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"` + long + `"}]}}}]}`
	path := "/v1/code/sessions/cse_01Ab/worker/events"
	r.send(t, path, "s1", "", []byte(body), nil)
	g := r.expect(t, r.first, "Anthropic")
	if why := unslimmed(g.raw, len(body), g.body); why != "" {
		t.Fatalf("not slimmed: %s", why)
	}
	if !strings.Contains(r.log.String(), "events    ") {
		t.Fatal(r.log)
	}
	plainSlim := g.raw
	// compressed: the slim body goes on compressed the same way, its header
	// and length describing the bytes sent
	z := gz(t, []byte(body))
	r.send(t, path, "s1", "", z, map[string]string{"Content-Encoding": "gzip"})
	g = r.expect(t, r.first, "Anthropic")
	if g.encoding != "gzip" || len(g.raw) >= len(z) {
		t.Fatalf("gzip upload: encoding %q, %d bytes on the wire, %d sent", g.encoding, len(g.raw), len(z))
	}
	if inflated := gunzip(t, g.raw); !bytes.Equal(inflated, plainSlim) {
		t.Fatalf("the compressed upload was slimmed otherwise:\n%s\n%s", inflated, plainSlim)
	}
	// already slim: the body is sent as it came
	r.send(t, path, "s1", "", []byte(`{"events":[]}`), nil)
	if g = r.expect(t, r.first, "Anthropic"); string(g.raw) != `{"events":[]}` {
		t.Fatalf("%s", g.raw)
	}
	// another path under the same session is never slimmed
	r.send(t, path+"/stream", "s1", "", []byte(body), nil)
	if g = r.expect(t, r.first, "Anthropic"); len(g.raw) != len(body) {
		t.Fatal("a non-events upload was changed")
	}
}

// The kept tool output is random base64 and can spell any run of S's: even a
// 64-char run is just the bytes 49 24 92 repeated. The check reads the
// signature field, so a correctly slimmed body that spells the run is clean,
// while a signature the slimmer left in is still named.
func TestTheSignatureCheckReadsTheFieldNotTheBytes(t *testing.T) {
	spell := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x49, 0x24, 0x92}, 16))
	if spell != strings.Repeat("S", 64) {
		t.Fatalf("the fixture does not spell the collision: %q", spell)
	}
	long := spell + strings.Repeat("A", 8000)
	body := []byte(`{"events":[{"payload":{"type":"assistant","message":{"content":[{"type":"thinking","signature":"` + strings.Repeat("S", 900) + `"}]}}},` +
		`{"payload":{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u","content":"` + long + `"}]}}}]}`)
	v, err := ordjson.Parse(body)
	if err != nil {
		t.Fatal(err)
	}
	shrink := func(string, string) (string, string, bool) {
		t.Fatal("the fixture holds no image")
		return "", "", false
	}
	if !slimEvents(v, shrink) {
		t.Fatal("the fixture was not slimmed")
	}
	slim := ordjson.Marshal(v, false)
	if !strings.Contains(string(slim), strings.Repeat("S", 64)) {
		t.Fatal("the fixture's collision is not in the kept output")
	}
	var parsed map[string]any
	if err := json.Unmarshal(slim, &parsed); err != nil {
		t.Fatal(err)
	}
	if why := unslimmed(slim, len(body), parsed); why != "" {
		t.Fatalf("a correctly slimmed body reads as unslimmed: %s", why)
	}
	// teeth: a signature the slimmer did not empty is still named, and so are
	// an uncut body and one that is not JSON.
	var kept map[string]any
	if err := json.Unmarshal([]byte(`{"events":[{"payload":{"message":{"content":[{"type":"thinking","signature":"`+strings.Repeat("S", 900)+`"}]}}}]}`), &kept); err != nil {
		t.Fatal(err)
	}
	if why := unslimmed([]byte(`{"events":[]}`), 100, kept); !strings.Contains(why, "signature") {
		t.Fatalf("a surviving signature is not named: %q", why)
	}
	if why := unslimmed(make([]byte, 60), 100, nil); !strings.Contains(why, "cut") {
		t.Fatalf("an uncut body is not named: %q", why)
	}
	if why := unslimmed([]byte(`not json`), 100, nil); !strings.Contains(why, "not JSON") {
		t.Fatalf("a non-JSON body is not named: %q", why)
	}
}

// A handoff for another edge is never touched by a request that asks for its profile.
func TestARequestNeverTakesAnotherEdgesHandoff(t *testing.T) {
	r := newEdgeRig(t, func(e *Edge, _ *edgeRig) { e.Parent, e.ParentStarted = os.Getpid(), "start-me" })
	r.word(t, "gw")
	h := handoff(r.otherU, "gw-key", "h6", 600, "start-600")
	write(t, filepath.Join(r.bridge, "switch-gw.json"), h)
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	r.expect(t, r.route, "the route")
	if b, _ := os.ReadFile(filepath.Join(r.bridge, "switch-gw.json")); string(b) != string(h) {
		t.Fatal("another edge's handoff was touched")
	}
}

// everyEdgeMainEnv is every environment variable EdgeMain reads by name
// (agentproxy/edgemain.go, kept honest by
// TestEdgeMainFixtureEnvCoversEveryEdgeMainRead): the caller's ticket-budget
// knobs it parses first, and the route, daemon and plain-edge configuration
// it validates before the lease it must reach. A fixture that invokes
// EdgeMain owns every one of them — an inherited ticket knob refuses the
// launch outright ("a shared edge cannot enforce a per-launch ticket"), an
// inherited RC_TIERS or RC_MODEL_MAP refuses on JSON before the check the
// fixture expects, and an inherited RC_DAEMON_CORE moves a plain-edge
// fixture onto the daemon branch entirely.
var everyEdgeMainEnv = append([]string{
	budget.RemainingBudgetEnv, budget.MaxAttemptBudgetEnv,
	budget.MeteredBudgetEnv, budget.MeteredReserveEnv,
},
	"RC_DAEMON_CORE", "RC_DAEMON_STATE", "RC_DAEMON_PROFILES", "RC_DAEMON_LEASE",
	"RC_UPSTREAM", "RC_KEY_FILE", "RC_PARENT_PID", "RC_PARENT_STARTED",
	"RC_TIERS", "RC_MODEL_MAP", "RC_INFERENCE", "RC_LOG",
	"RC_ROUTE_PROFILE", "RC_ROUTE_MODEL",
)

// isolateEdgeMainEnv owns, for one test, every variable in everyEdgeMainEnv
// before the fixture sets its own values. The ticket knobs are removed
// outright — ParseTicketBudget reads them with os.LookupEnv, which counts an
// empty value as set — and each RC_ variable is set empty, which every
// EdgeMain read treats as absent. Everything is restored at cleanup, so a
// polluted operator shell cannot decide a fixture's outcome and a cleared
// environment cannot leak into the next test. Subprocess fixtures call this
// before copying os.Environ() into cmd.Env, so the child inherits the
// fixture's ownership too.
func isolateEdgeMainEnv(t *testing.T) {
	t.Helper()
	for _, k := range everyEdgeMainEnv {
		if strings.HasPrefix(k, "RC_") {
			t.Setenv(k, "")
			continue
		}
		v, had := os.LookupEnv(k)
		t.Cleanup(func() {
			if had {
				os.Setenv(k, v)
			} else {
				os.Unsetenv(k)
			}
		})
		os.Unsetenv(k)
	}
}

// Every EdgeMain fixture's isolation is only as wide as everyEdgeMainEnv, so
// the list is checked against the source rather than memory: every variable
// EdgeMain reads by name must be fixture-owned, and the ticket-budget parse
// (whose keys live behind budget.ParseTicketBudget, not in this file) must
// still be the only LookupEnv read. A new environment read in edgemain.go
// fails here until a fixture owner registers it — until then the operator's
// shell would be answering for it.
func TestEdgeMainFixtureEnvCoversEveryEdgeMainRead(t *testing.T) {
	src, err := os.ReadFile("edgemain.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if !strings.Contains(text, "budget.ParseTicketBudget(") {
		t.Fatal("edgemain.go no longer parses the ticket budget the way everyEdgeMainEnv assumes — update the list and this test together")
	}
	owned := map[string]bool{}
	for _, k := range everyEdgeMainEnv {
		owned[k] = true
	}
	for _, m := range regexp.MustCompile(`os\.Getenv\("([^"]+)"\)`).FindAllStringSubmatch(text, -1) {
		if !owned[m[1]] {
			t.Fatalf("edgemain.go reads %s from the environment but no fixture isolation owns it: add it to everyEdgeMainEnv", m[1])
		}
	}
}

// edge-proxy as a process: reads its key and deletes the file, serves, follows
// its edge, says what it holds and takes it back when it ends.
func TestEdgeProxyAsAProcess(t *testing.T) {
	if os.Getenv("EDGE_PROXY_HELPER") == "1" {
		os.Exit(EdgeMain(strings.Split(os.Getenv("EDGE_PROXY_ARGS"), " "), "", os.Stdout, os.Stderr))
	}
	isolateEdgeMainEnv(t) // the child copies this environment: every EdgeMain read must be fixture-owned
	state := t.TempDir()
	keyFile := filepath.Join(state, "route-key.1.abc")
	write(t, keyFile, []byte("sk-route-key"))
	edge := exec.Command("sleep", "30") // the edge the proxy follows
	if err := edge.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { edge.Process.Kill(); edge.Wait() }()
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	started, _ := ProcStarted(edge.Process.Pid)
	cmd := exec.Command(os.Args[0], "-test.run=^TestEdgeProxyAsAProcess$")
	cmd.Env = append(os.Environ(), "EDGE_PROXY_HELPER=1",
		"EDGE_PROXY_ARGS=--listen 127.0.0.1:"+itoa(port)+" --ca-dir "+filepath.Join(state, "ca"),
		"RC_UPSTREAM=http://127.0.0.1:9", "RC_KEY_FILE="+keyFile, "RC_PARENT_PID="+itoa(edge.Process.Pid),
		"RC_PARENT_STARTED="+started, "RC_INFERENCE="+filepath.Join(state, "inference"), "RC_TIERS={}")
	var errs, out syncBuf
	cmd.Stderr = &errs
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer cmd.Process.Kill()
	// Ready is the line naming this process and its port, not a port that
	// answers; by then what it holds is published.
	waitFor(t, "the proxy ready", func() bool {
		return strings.Contains(out.String(), "READY pid="+itoa(cmd.Process.Pid)+" port="+itoa(port)+"\n")
	})
	held := filepath.Join(state, "held."+itoa(edge.Process.Pid)+".json")
	if _, err := os.Stat(held); err != nil {
		t.Fatal("ready before held.<edge>.json was published")
	}
	if c, err := net.Dial("tcp4", "127.0.0.1:"+itoa(port)); err != nil {
		t.Fatal("ready but not listening")
	} else {
		c.Close()
	}
	if _, err := os.Stat(keyFile); err == nil {
		t.Fatal("the proxy did not consume the route key")
	}
	if _, err := os.Stat(filepath.Join(state, "ca", "ca.pem")); err != nil {
		t.Fatal("no CA")
	}
	// a handoff naming the edge is taken within a second and acknowledged
	write(t, filepath.Join(state, "switch-gw.json"), handoff("http://127.0.0.1:1", "k", "h1", edge.Process.Pid, started))
	waitFor(t, "the handoff taken", func() bool {
		b, _ := os.ReadFile(held)
		return strings.Contains(string(b), `"h1"`)
	})
	none(t, state, "switch-*")
	// it ends with its edge, and takes its record with it
	edge.Process.Kill()
	edge.Wait()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("the proxy outlived its edge\n%s", errs.String())
	}
	if _, err := os.Stat(held); err == nil {
		t.Fatal("what it held outlives it")
	}
}

func TestEdgeProxySIGQUITCleansUpHeldRecord(t *testing.T) {
	if os.Getenv("EDGE_PROXY_HELPER") == "1" {
		os.Exit(EdgeMain(strings.Split(os.Getenv("EDGE_PROXY_ARGS"), " "), "", os.Stdout, os.Stderr))
	}
	isolateEdgeMainEnv(t)
	state := t.TempDir()
	keyFile := filepath.Join(state, "route-key.1.sigquit")
	write(t, keyFile, []byte("sk-route-key"))
	edge := exec.Command("sleep", "30")
	if err := edge.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = edge.Process.Kill(); _ = edge.Wait() }()
	started, _ := ProcStarted(edge.Process.Pid)
	cmd := exec.Command(os.Args[0], "-test.run=^TestEdgeProxySIGQUITCleansUpHeldRecord$")
	cmd.Env = append(os.Environ(), "EDGE_PROXY_HELPER=1",
		"EDGE_PROXY_ARGS=--listen 127.0.0.1:0 --ca-dir "+filepath.Join(state, "ca"),
		"RC_UPSTREAM=http://127.0.0.1:9", "RC_KEY_FILE="+keyFile, "RC_PARENT_PID="+itoa(edge.Process.Pid),
		"RC_PARENT_STARTED="+started, "RC_INFERENCE="+filepath.Join(state, "inference"), "RC_TIERS={}")
	var errs, out syncBuf
	cmd.Stderr = &errs
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitFor(t, "the proxy ready", func() bool {
		return strings.Contains(out.String(), "READY pid="+itoa(cmd.Process.Pid)+" ")
	})
	held := filepath.Join(state, "held."+itoa(edge.Process.Pid)+".json")
	if _, err := os.Stat(held); err != nil {
		t.Fatal("ready before held.<edge>.json was published")
	}
	if err := cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("EdgeMain exited non-zero on SIGQUIT: %v\n%s", err, errs.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("EdgeMain did not exit on SIGQUIT\n%s", errs.String())
	}
	if _, err := os.Stat(held); err == nil {
		t.Fatal("held.<edge>.json remained after SIGQUIT")
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(25 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The failed starts of test_no_failed_start_ever_leaves_the_route_key_behind,
// from the proxy's side: whatever it refuses, the key file is gone.
func TestEdgeProxyConsumesTheKeyEvenWhenItCannotStart(t *testing.T) {
	isolateEdgeMainEnv(t) // an inherited ticket knob or RC_ value would refuse before the key is even read
	state := t.TempDir()
	keyFile := filepath.Join(state, "route-key.1.abc")
	write(t, keyFile, []byte("sk"))
	t.Setenv("RC_UPSTREAM", "http://127.0.0.1:9")
	t.Setenv("RC_KEY_FILE", keyFile)
	t.Setenv("RC_INFERENCE", filepath.Join(state, "inference"))
	if code := EdgeMain([]string{"--listen", "127.0.0.1:0"}, "", io.Discard, io.Discard); code == 0 { // no --ca-dir
		t.Fatal("started without a CA directory")
	}
	if _, err := os.Stat(keyFile); err == nil {
		t.Fatal("the key file stayed after a refused start")
	}
}

// A lease-configured EdgeMain start reaches lease validation no matter what
// the caller's environment holds: the fixture is hermetic from the operator's
// shell, so the refusal below is the lease configuration's even when the
// caller carries a real ticket budget and hostile RC_ values — everything
// EdgeMain parses before lease validation (agentproxy/edgemain.go: the
// ticket knobs, then RC_TIERS and RC_MODEL_MAP as JSON, then the daemon
// configuration this fixture leaves incomplete on purpose). The pollution is
// embedded, so a clean CI proves the isolation too.
func TestEdgeMainLeaseValidationIgnoresTheCallersTicketBudget(t *testing.T) {
	t.Setenv(budget.RemainingBudgetEnv, "1000000")
	t.Setenv(budget.MaxAttemptBudgetEnv, "500000")
	t.Setenv("RC_TIERS", "not-json")
	t.Setenv("RC_MODEL_MAP", "not-json")
	t.Setenv("RC_PARENT_PID", "not-a-pid")
	isolateEdgeMainEnv(t)
	state := t.TempDir()
	keyFile := filepath.Join(state, "route-key.1.abc")
	write(t, keyFile, []byte("sk"))
	t.Setenv("RC_DAEMON_CORE", filepath.Join(state, "ccmorph-core-daemon"))
	t.Setenv("RC_DAEMON_LEASE", "1")
	t.Setenv("RC_DAEMON_STATE", "")
	t.Setenv("RC_DAEMON_PROFILES", "")
	t.Setenv("RC_KEY_FILE", keyFile) // read and consumed before lease validation, so it must be a real file
	var errs bytes.Buffer
	if code := EdgeMain([]string{"--listen", "127.0.0.1:0", "--ca-dir", filepath.Join(state, "ca")}, "", io.Discard, &errs); code == 0 {
		t.Fatal("a daemon edge without its lease configuration started")
	}
	if strings.Contains(errs.String(), "ticket") {
		t.Fatalf("the caller's ticket budget decided before lease validation: %s", errs.String())
	}
	if !strings.Contains(errs.String(), "RC_DAEMON_STATE") {
		t.Fatalf("lease validation was not reached: %s", errs.String())
	}
}

// EdgeMain reads HTTPS_PROXY and forwards non-exempt CONNECT tunnels through it.
func TestEdgeProxyHonorsHTTPSProxy(t *testing.T) {
	if os.Getenv("EDGE_PROXY_UPSTREAM_HELPER") == "1" {
		os.Exit(EdgeMain(strings.Split(os.Getenv("EDGE_PROXY_ARGS"), " "), "", os.Stdout, os.Stderr))
	}
	isolateEdgeMainEnv(t) // the child copies this environment: every EdgeMain read must be fixture-owned
	var mu sync.Mutex
	var seenConnects []string
	upProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		seenConnects = append(seenConnects, r.Host)
		mu.Unlock()
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		c, _, err := hj.Hijack()
		if err != nil {
			return
		}
		c.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nOK-FROM-UPSTREAM-PROXY"))
		c.Close()
	}))
	defer upProxy.Close()

	state := t.TempDir()
	keyFile := filepath.Join(state, "route-key.1.up")
	write(t, keyFile, []byte("sk-route-key"))
	started, _ := ProcStarted(os.Getpid())

	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTPS_PROXY", upProxy.URL)
	cmd := exec.Command(os.Args[0], "-test.run=^TestEdgeProxyHonorsHTTPSProxy$")
	cmd.Env = append(os.Environ(),
		"EDGE_PROXY_UPSTREAM_HELPER=1",
		"EDGE_PROXY_ARGS=--listen 127.0.0.1:0 --ca-dir "+filepath.Join(state, "ca"),
		"RC_UPSTREAM=http://127.0.0.1:9", "RC_KEY_FILE="+keyFile, "RC_PARENT_PID="+itoa(os.Getpid()),
		"RC_PARENT_STARTED="+started, "RC_INFERENCE="+filepath.Join(state, "inference"), "RC_TIERS={}")
	var errs, out syncBuf
	cmd.Stderr = &errs
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	prefix := "READY pid=" + itoa(cmd.Process.Pid) + " port="
	waitFor(t, "the proxy ready", func() bool {
		return strings.Contains(out.String(), prefix) && strings.Contains(out.String(), "\n")
	})
	_, rest, _ := strings.Cut(out.String(), prefix)
	port, _, _ := strings.Cut(rest, "\n")

	conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, 3*time.Second)
	if err != nil {
		t.Fatalf("dial edge-proxy: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT response = %v err=%v\n%s", resp, err, errs.String())
	}
	payload, _ := io.ReadAll(br)
	if string(payload) != "OK-FROM-UPSTREAM-PROXY" {
		t.Fatalf("tunnel payload = %q, want OK-FROM-UPSTREAM-PROXY", string(payload))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenConnects) != 1 || seenConnects[0] != "example.com:443" {
		t.Fatalf("upstream proxy saw %v, want [example.com:443]", seenConnects)
	}
}

func TestEdgeCrossProducerForkStripsParentThinkingAndRejectsUnresolvedBareTier(t *testing.T) {
	rig := newEdgeRig(t, nil)
	// Parent session runs on route (gw), establishing parent producer in e.pins.
	if status, _ := rig.post(t, "/v1/messages", "s1", "", "claude-opus-5-5", "parent prompt"); status != http.StatusOK {
		t.Fatalf("parent turn status = %d", status)
	}
	<-rig.route

	// Fork pinned to first-party account with explicit concrete model.
	reviewMarked := stagePick(t, rig.e.AgentsDir(), "s1", "Review diff", Pick{Word: "account", Model: "claude-fable-5-2", Strict: true})
	turn1 := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"parent prompt"},{"role":"assistant","content":[{"type":"thinking","thinking":"gw","signature":"opaque-foreign-sig"},{"type":"redacted_thinking","data":"xyz"},{"type":"text","text":"ok"}]},{"role":"user","content":"STOP.\nDirective: ` + jsonEscapedContent(reviewMarked) + `"}]}`)
	if status, _ := rig.send(t, "/v1/messages", "s1", "fork-edge-1", turn1, nil); status != http.StatusOK {
		t.Fatalf("fork turn 1 status = %d", status)
	}
	got1 := <-rig.first
	if strings.Contains(string(got1.raw), "opaque-foreign-sig") || strings.Contains(string(got1.raw), "redacted_thinking") {
		t.Fatalf("edge fork turn 1 leaked foreign thinking to first party: %s", got1.raw)
	}

	turn2 := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"parent prompt"},{"role":"assistant","content":[{"type":"thinking","thinking":"gw","signature":"opaque-foreign-sig"},{"type":"text","text":"ok"}]},{"role":"user","content":"STOP.\nDirective: ` + jsonEscapedContent(reviewMarked) + `"},{"role":"assistant","content":[{"type":"thinking","thinking":"fable","signature":"fable-own-sig"},{"type":"text","text":"done"}]},{"role":"user","content":"tool result"}]}`)
	if status, _ := rig.send(t, "/v1/messages", "s1", "fork-edge-1", turn2, nil); status != http.StatusOK {
		t.Fatalf("fork turn 2 status = %d", status)
	}
	got2 := <-rig.first
	if strings.Contains(string(got2.raw), "opaque-foreign-sig") {
		t.Fatalf("edge fork turn 2 leaked foreign parent thinking: %s", got2.raw)
	}
	if !strings.Contains(string(got2.raw), "fable-own-sig") {
		t.Fatalf("edge fork turn 2 stripped fork's own thinking: %s", got2.raw)
	}

	// Bare tier alias on account without account-tiers.json: matching family passes, mismatching fails 502.
	matchMarked := stagePick(t, rig.e.AgentsDir(), "s1", "Sonnet match", Pick{Word: "account", Model: "sonnet", Strict: true})
	if status, _ := rig.post(t, "/v1/messages", "s1", "tier-ok", "claude-sonnet-5-5", matchMarked); status != http.StatusOK {
		t.Fatalf("matching family bare tier should succeed, got %d", status)
	}
	gotTier := <-rig.first
	if !strings.Contains(string(gotTier.raw), `"claude-sonnet-5-5"`) {
		t.Fatalf("bare tier rewrote matching claude-sonnet-5-5: %s", gotTier.raw)
	}

	mismatchMarked := stagePick(t, rig.e.AgentsDir(), "s1", "Sonnet mismatch", Pick{Word: "account", Model: "sonnet", Strict: true})
	if status, _ := rig.post(t, "/v1/messages", "s1", "tier-bad", "claude-opus-5-5", mismatchMarked); status != http.StatusBadGateway {
		t.Fatalf("unresolvable bare tier on strict pick should 502, got %d", status)
	}

	// Explicit full Claude ID on a strict pick must NOT collapse through the route's family tier (opus -> route-opus).
	idFull := NewPinMarker()
	if err := LeaveMarkedPick(rig.e.AgentsDir(), "s1", idFull, Pick{Word: "route", Model: "claude-opus-4-8", Strict: true}); err != nil {
		t.Fatal(err)
	}
	if status, _ := rig.post(t, "/v1/messages", "s1", "full-id-1", "claude-opus-5-5", AppendPinMarker("Explicit full ID", idFull)); status != http.StatusOK {
		t.Fatalf("explicit full ID strict pick failed: %d", status)
	}
	gotFull := <-rig.route
	if !strings.Contains(string(gotFull.raw), `"claude-opus-4-8"`) {
		t.Fatalf("strict full ID was collapsed through family tier: %s", gotFull.raw)
	}

	// An earlier unbound turn left a live loop pin for this agent.
	if status, _ := rig.post(t, "/v1/messages", "s1", "expired-marker", "claude-opus-5-5", "ordinary turn"); status != http.StatusOK {
		t.Fatalf("initial unbound turn: %d", status)
	}
	<-rig.route
	// Unbound agent carrying an expired/missing strict marker must 502 instead of falling back to route.
	if status, _ := rig.post(t, "/v1/messages", "s1", "expired-marker", "claude-opus-5-5", AppendPinMarker("Gone", NewPinMarker())); status != http.StatusBadGateway {
		t.Fatalf("missing strict marker on edge must 502, got %d", status)
	}

	// Unbound agent carrying a strict marker with NO SessionHeader must still fail closed (502).
	noSessBody, err := json.Marshal(map[string]any{
		"model":    "claude-opus-5-5",
		"messages": []map[string]any{{"role": "user", "content": AppendPinMarker("Gone", NewPinMarker())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := rig.send(t, "/v1/messages", "", "no-session-agent", noSessBody, nil); status != http.StatusBadGateway {
		t.Fatalf("missing strict marker with empty SessionHeader must 502, got %d", status)
	}

	// Non-first-party strict bare tier must NOT pass through claude-<tier>-* when tier is unconfigured.
	if got, err := (TargetSpec{}).resolveExplicit(Pick{Model: "haiku", Strict: true}, "claude-haiku-5-5", true); err == nil || got != "" {
		t.Fatalf("non-first-party strict bare tier leaked claude model ID: %q", got)
	}

	// Cross-producer fork Turn 2+ after pinTTL expiry (cold e.pins) must strip only
	// messages[:ForkPrefix] and preserve the fork's own signatures at messages[ForkPrefix:].
	rig.e.pins.mu.Lock()
	rig.e.pins.m = map[string]loopPin{}
	rig.e.pins.mu.Unlock()
	if status, _ := rig.send(t, "/v1/messages", "s1", "fork-edge-1", turn2, nil); status != http.StatusOK {
		t.Fatalf("fork turn 2 after pinTTL expiry status = %d", status)
	}
	got2Cold := <-rig.first
	if strings.Contains(string(got2Cold.raw), "opaque-foreign-sig") {
		t.Fatalf("cold-pin fork turn 2 leaked foreign parent thinking: %s", got2Cold.raw)
	}
	if !strings.Contains(string(got2Cold.raw), "fable-own-sig") {
		t.Fatalf("cold-pin fork turn 2 destroyed fork's own thinking: %s", got2Cold.raw)
	}

	// Bound pick with undecodable POST /v1/messages body must fail closed (502) instead of
	// forwarding unrewritten body.
	if status, _ := rig.send(t, "/v1/messages", "s1", "fork-edge-1", []byte("not-json"), nil); status != http.StatusBadGateway {
		t.Fatalf("undecodable bound POST /v1/messages body must 502, got %d", status)
	}

	// Compaction below ForkPrefix must permanently clear ForkPrefix on disk so when
	// the fork's own history later grows back past the old boundary, its own thinking
	// signatures at messages[:oldForkPrefix] are preserved.
	compactedBody, err := json.Marshal(map[string]any{
		"model":    "claude-opus-5-5",
		"messages": []map[string]any{{"role": "user", "content": "compacted summary"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := rig.send(t, "/v1/messages", "s1", "fork-edge-1", compactedBody, nil); status != http.StatusOK {
		t.Fatalf("compacted fork turn status = %d", status)
	}
	<-rig.first
	if bound, ok := Bound(rig.e.AgentsDir(), "fork-edge-1"); !ok || bound.ForkPrefix != 0 {
		t.Fatalf("compaction below ForkPrefix must permanently zero ForkPrefix: ok=%v bound=%+v", ok, bound)
	}
	regrownBody, err := json.Marshal(map[string]any{
		"model": "claude-opus-5-5",
		"messages": []map[string]any{
			{"role": "user", "content": "compacted summary"},
			{"role": "assistant", "content": []map[string]any{
				{"type": "thinking", "thinking": "post-compact fork thought", "signature": "post-compact-sig"},
				{"type": "text", "text": "step 1"},
			}},
			{"role": "user", "content": "next step"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := rig.send(t, "/v1/messages", "s1", "fork-edge-1", regrownBody, nil); status != http.StatusOK {
		t.Fatalf("regrown post-compaction fork turn status = %d", status)
	}
	gotRegrown := <-rig.first
	if !strings.Contains(string(gotRegrown.raw), "post-compact-sig") {
		t.Fatalf("post-compaction regrown fork lost its own thinking signature: %s", gotRegrown.raw)
	}
}
