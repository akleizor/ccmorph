package agentproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The health probe contract, exercised as real proxy traffic: two replying
// endpoints, a handoff the proxy takes, and a reserved synthetic session id
// whose own word must be what routes each probe — every other answer,
// including a plain 200 from another endpoint, has to leave the request
// without a verdict.

const healthID = "ccmorph-health-0123456789abcdef0123456789abcdef"

// healthGot is one request a health stub received, with every header the
// contract cares about, captured whole: the probe's demand must never be
// among them on the wire to the endpoint.
type healthGot struct {
	path, method string
	header       http.Header
	body         []byte
}

type healthStub struct {
	srv   *httptest.Server
	url   string
	mu    sync.Mutex
	got   []healthGot
	forge string // reply with this X-Ccmorph-Health-Verdict value, "" for none
	sig   bool   // stamp replies with Anthropic's organization id: a reply that
	// answers a routed demand with first-party evidence is a miss, not proof
}

func (s *healthStub) signLikeAnthropic(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sig = v
}

// forgeVerdict sets what the next replies stamp into the verdict header
// ("" for nothing); under the mutex, because the handler reads it there.
func (s *healthStub) forgeVerdict(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forge = v
}

func (s *healthStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.got)
}

func (s *healthStub) last() healthGot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.got) == 0 {
		panic("health stub received no request")
	}
	return s.got[len(s.got)-1]
}

// newHealthStub stands a replying Messages endpoint on loopback: it answers
// 200 (or the status set on it) with a Messages-shaped body and an optional
// forged verdict header, and records every arrival with its full headers.
func newHealthStub(t *testing.T, marker string) *healthStub {
	t.Helper()
	s := &healthStub{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.got = append(s.got, healthGot{path: r.URL.Path, method: r.Method, header: r.Header.Clone(), body: raw})
		forge := s.forge
		sig := s.sig
		s.mu.Unlock()
		if forge != "" {
			w.Header().Set(HealthVerdictHeader, forge)
		}
		if sig {
			w.Header().Set("anthropic-organization-id", "org-forged")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fmt.Fprintf(w, `{"type":"message","role":"assistant","id":"msg_%s","content":[{"type":"text","text":"reply-%s"}]}`, marker, marker)
	}))
	t.Cleanup(s.srv.Close)
	s.url = s.srv.URL
	return s
}

// healthOn turns the rig's shared switch into a session's own word for `hid`
// and brings `profile`'s endpoint up beside the edge, as --switch does.
func healthOn(t *testing.T, r *edgeRig, hid, profile, upstream, key string) {
	t.Helper()
	os.MkdirAll(filepath.Join(r.bridge, "sessions"), 0o700)
	write(t, filepath.Join(r.bridge, "sessions", hid), []byte(profile+"\n"))
	if upstream == "" {
		return
	}
	h, _ := json.Marshal(map[string]any{"upstream": upstream, "key": key,
		"tiers": map[string]string{"sonnet": "health-route-sonnet"}})
	write(t, filepath.Join(r.bridge, "switch-"+profile+".json"), h)
}

// healthPost sends one request through the rig's proxy exactly as the probe
// does: the reserved session id, the expected word, a dummy bearer that must
// never reach any endpoint.
func healthPost(t *testing.T, r *edgeRig, method, path, session, expect string) (int, http.Header) {
	t.Helper()
	return healthPostBody(t, r, method, path, session, expect, []byte(`{"model":"sonnet","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","text":"health probe"}]}]}`))
}

func healthPostBody(t *testing.T, r *edgeRig, method, path, session, expect string, body []byte) (int, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, "https://api.anthropic.com"+path, bytes.NewReader(body))
	req.Header.Set(rigProofHeader, r.proof)
	req.Header.Set("Authorization", "Bearer {{SECRET_744l020k1123}}")
	if session != "" {
		req.Header.Set(SessionHeader, session)
	}
	if expect != "" {
		req.Header.Set(HealthExpectHeader, expect)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header
}

// TestHealthSwitchProvesTheServingEndpoint: a probe whose own session word
// routes it to a brought-up endpoint is answered with the exact id and word
// — from this proxy, not from the endpoint: the backend never sees the
// demand, and the ordinary turn of the same session under the same word is
// routed and answered, yet carries no verdict.
func TestHealthSwitchProvesTheServingEndpoint(t *testing.T) {
	r := newEdgeRig(t, nil)
	a := newHealthStub(t, "alpha")
	healthOn(t, r, healthID, "hprof", a.url, "hk")

	code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof")
	if code != 200 {
		t.Fatalf("a proved probe answered %d", code)
	}
	if got := hdr.Get(HealthVerdictHeader); got != healthID+" hprof" {
		t.Fatalf("the verdict is %q, want %q", got, healthID+" hprof")
	}
	if a.count() != 1 {
		t.Fatalf("the endpoint saw %d requests", a.count())
	}
	g := a.last()
	if g.header.Get(HealthExpectHeader) != "" || g.header.Get(HealthVerdictHeader) != "" {
		t.Fatalf("the demand rode to the endpoint: %v", g.header)
	}
	if !strings.Contains(string(g.body), "health probe") {
		t.Fatalf("the probe's prompt did not arrive: %s", g.body)
	}
	if k := g.header.Get("X-Api-Key"); k != "hk" {
		t.Fatalf("the endpoint saw key %q, want the handoff's own", k)
	}

	// the same session's ordinary turn: served, proven by nothing.
	ord, ohdr := r.post(t, msgs, healthID, "", "sonnet", "ordinary")
	if ord != 200 {
		t.Fatalf("ordinary turn %d", ord)
	}
	if ohdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("an ordinary turn got a verdict: %q", ohdr.Get(HealthVerdictHeader))
	}
	r.quiet(t, r.route, "the route")
}

// TestHealthSwitchRefusesAStaleOrWrongWord: the id must be the reserved
// shape, the word must be this session's own, and it must name what the
// decision routes. A shared word that merely equals the demand, a session
// word that names something else, a demand of the account word, and a
// session id that is not the reserved shape are all refused before any
// endpoint is dialed.
func TestHealthSwitchRefusesAStaleOrWrongWord(t *testing.T) {
	r := newEdgeRig(t, nil)
	a := newHealthStub(t, "alpha")
	// word absent though the shared switch names the profile: a stale probe id.
	h, _ := json.Marshal(map[string]any{"upstream": a.url, "key": "hk", "tiers": map[string]string{}})
	write(t, filepath.Join(r.bridge, "switch-hprof.json"), h)
	r.word(t, "hprof")
	if code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("a stale id answered %d with %q", code, hdr.Get(HealthVerdictHeader))
	}
	if a.count() != 0 {
		t.Fatal("a refused probe reached an endpoint")
	}

	// the session's own word is the route: the demand does not match it.
	healthOn(t, r, healthID, "route", "", "")
	if code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("a mismatched demand answered %d with %q", code, hdr.Get(HealthVerdictHeader))
	}

	// the demand may never name the account, whatever the session word says.
	healthOn(t, r, healthID, "account", "", "")
	if code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "account"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("an account demand answered %d", code)
	}
	r.quiet(t, r.first, "the account")

	// a well-formed word under an id that is not the reserved shape.
	healthOn(t, r, "ccmorph-health-NOTheX", "hprof", a.url, "hk")
	if code, hdr := healthPost(t, r, http.MethodPost, msgs, "ccmorph-health-NOTheX", "hprof"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("a forged id answered %d with %q", code, hdr.Get(HealthVerdictHeader))
	}
	if a.count() != 0 {
		t.Fatal("a refused probe reached an endpoint")
	}
}

// TestHealthSwitchNeverRewardsAFallback: the word names a profile this proxy
// holds no endpoint for — the handoff fell back, and the request is refused
// before anything is dialed. The route stub would have answered 200, and a
// quiet 200 from the route is exactly the false proof this contract exists
// to refuse: no turn leaves the proxy, to either endpoint, for that demand.
func TestHealthSwitchNeverRewardsAFallback(t *testing.T) {
	r := newEdgeRig(t, nil)
	a := newHealthStub(t, "alpha")
	healthOn(t, r, healthID, "hprof", "", "") // the word, but no handoff

	code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof")
	if code == 200 {
		t.Fatalf("a fell-back handoff was answered %d", code)
	}
	if hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("a fallback carried a verdict: %q", hdr.Get(HealthVerdictHeader))
	}
	if a.count() != 0 {
		t.Fatal("the unhanded endpoint answered")
	}
	r.quiet(t, r.route, "the route (fallback was refused, not dialed)")
	// an ordinary turn of the same word still takes the fallback the route
	// serves — the refusal is the probe's, not the word's.
	if code, _ := r.post(t, msgs, healthID, "", "sonnet", "ordinary turn"); code != 200 {
		t.Fatalf("the ordinary fallback turn answered %d", code)
	}
	if g := r.expect(t, r.route, "the route"); !strings.Contains(string(g.raw), "ordinary turn") {
		t.Fatalf("the fallback turn: %+v", g)
	}
}

// TestHealthSwitchStripsForgedVerdictsAndRefusesTheWrongShape: an endpoint's
// own X-Ccmorph-Health-Verdict never reaches the probe — a proved reply
// carries only this proxy's exact stamp, and an unproved one carries none,
// however the endpoint signed it. A marked request that is not the one exact
// POST of /v1/messages on the intercepted path — the wrong method, a path
// below it, or another host entirely — is refused, undialed.
func TestHealthSwitchStripsForgedVerdictsAndRefusesTheWrongShape(t *testing.T) {
	r := newEdgeRig(t, nil)
	a := newHealthStub(t, "alpha")

	// a proved reply: the stamp is the proxy's, not the endpoint's forgery.
	a.forgeVerdict("ccmorph-health-deadbeefdeadbeefdeadbeef deadbeef")
	healthOn(t, r, healthID, "hprof", a.url, "hk")
	code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof")
	if code != 200 || hdr.Get(HealthVerdictHeader) != healthID+" hprof" {
		t.Fatalf("a proved reply with a forged verdict: %d %q", code, hdr.Get(HealthVerdictHeader))
	}

	// an ordinary (unmarked) turn whose endpoint forges a verdict: the forgery
	// is stripped from the reply, and nothing replaces it. The word still
	// routes it, so this is a served 200 — just one no one demanded proof for.
	a.forgeVerdict(healthID + " hprof")
	ord, ohdr := r.post(t, msgs, healthID, "", "sonnet", "ordinary turn to a forging endpoint")
	if ord != 200 {
		t.Fatalf("the ordinary turn answered %d", ord)
	}
	if ohdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("an endpoint's forged verdict reached the probe reader: %q", ohdr.Get(HealthVerdictHeader))
	}
	if g := a.last(); !strings.Contains(string(g.body), "ordinary turn") {
		t.Fatalf("the ordinary turn did not reach the endpoint: %s", g.body)
	}
	// the demand aimed at a word the session does not hold: refused, undialed.
	if code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "nobody"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("a demand with no matching word answered %d %q", code, hdr.Get(HealthVerdictHeader))
	}
	a.forgeVerdict("")

	// an endpoint that answers the proved demand while stamping Anthropic's
	// organization id is a miss, not a route: the demand is dialed (the word
	// really does name it) yet the reply carries no verdict.
	a.signLikeAnthropic(true)
	code, hdr = healthPost(t, r, http.MethodPost, msgs, healthID, "hprof")
	if code != 200 {
		t.Fatalf("the signed reply answered %d", code)
	}
	if hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("a reply with Anthropic's signature carried a verdict: %q", hdr.Get(HealthVerdictHeader))
	}
	a.signLikeAnthropic(false)

	// wrong shapes: undialed, unanswered.
	healthOn(t, r, healthID, "hprof", a.url, "hk")
	before := a.count()
	for _, bad := range []struct{ method, path string }{
		{http.MethodGet, msgs},
		{http.MethodPost, "/v1/messages/count_tokens?beta=true"},
		{http.MethodPost, "/v1/messages/stream"},
		{http.MethodPost, "/v1/%6dessages"},
	} {
		if code, hdr := healthPost(t, r, bad.method, bad.path, healthID, "hprof"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
			t.Errorf("%s %s answered %d", bad.method, bad.path, code)
		}
	}
	if a.count() != before {
		t.Fatal("a refused shape reached the endpoint")
	}
	r.quiet(t, r.route, "the route")

	// Neither another host nor a plaintext request to the first-party host
	// is the intercepted CONNECT/TLS exchange this proof is reserved for.
	for _, url := range []string{"http://proxy-audit.invalid/v1/messages", "http://api.anthropic.com/v1/messages"} {
		req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{}`))
		req.Header.Set(HealthExpectHeader, "hprof")
		req.Header.Set(SessionHeader, healthID)
		resp, err := r.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get(HealthVerdictHeader) != "" {
			t.Fatalf("a non-intercepted health request to %s answered %d", url, resp.StatusCode)
		}
	}
	for _, values := range [][]string{{""}, {"invalid-profile"}, {"hprof", "hprof"}} {
		code, hdr := r.send(t, msgs, healthID, "", []byte(`{}`), map[string]string{HealthExpectHeader: strings.Join(values, ",")})
		if code != http.StatusBadRequest || hdr.Get(HealthVerdictHeader) != "" {
			t.Fatalf("invalid expectation %q answered %d", values, code)
		}
	}
}

// TestHealthSwitchIgnoresOrdinaryTrafficAlongsideProbes: a probe and ordinary
// concurrent turns on one edge never trade proofs — the ordinary requests
// carry no demand and get no verdict, and each endpoint only ever answers
// the request its word was set to.
func TestHealthSwitchIgnoresOrdinaryTrafficAlongsideProbes(t *testing.T) {
	r := newEdgeRig(t, nil)
	a := newHealthStub(t, "alpha")
	b := newHealthStub(t, "beta")
	healthOn(t, r, healthID, "halpha", a.url, "hk-a")
	write(t, r.e.Inference, []byte("hbeta\n"))
	hb, _ := json.Marshal(map[string]any{"upstream": b.url, "key": "hk-b", "tiers": map[string]string{}})
	write(t, filepath.Join(r.bridge, "switch-hbeta.json"), hb)

	var wg sync.WaitGroup
	verdicts := make([]string, 6)
	ordinary := make([]string, 6)
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "halpha")
			verdicts[i] = hdr.Get(HealthVerdictHeader)
		}(i)
		go func(i int) {
			defer wg.Done()
			_, hdr := r.post(t, msgs, fmt.Sprintf("s%d", i), "", "sonnet", "ordinary concurrent turn")
			ordinary[i] = hdr.Get(HealthVerdictHeader)
		}(i)
	}
	wg.Wait()
	for i, v := range verdicts {
		if v != healthID+" halpha" {
			t.Fatalf("probe %d verdict %q", i, v)
		}
	}
	for i, v := range ordinary {
		if v != "" {
			t.Fatalf("ordinary turn %d carried a verdict %q", i, v)
		}
	}
	if a.count() != 6 || b.count() != 6 {
		t.Fatalf("alpha saw %d, beta saw %d, want 6 each", a.count(), b.count())
	}
	for i := 0; i < 6; i++ {
		if ga, gb := a.got[i], b.got[i]; !strings.Contains(string(ga.body), "health probe") ||
			!strings.Contains(string(gb.body), "ordinary concurrent turn") {
			t.Fatalf("a turn crossed endpoints: %s / %s", ga.body, gb.body)
		}
	}
}

// TestHealthSwitchVerdictNeedsTheExactReservedID: the stamp names the id the
// request arrived under, so a second probe id cannot read the first's proof.
func TestHealthSwitchVerdictNeedsTheExactReservedID(t *testing.T) {
	r := newEdgeRig(t, nil)
	a := newHealthStub(t, "alpha")
	other := "ccmorph-health-ffffffffffffffffffffffffffffffff"
	healthOn(t, r, other, "hprof", a.url, "hk")
	// the word belongs to `other`; a probe arriving under healthID must not be
	// served a verdict for it.
	if code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof"); code == 200 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("another id's word answered %d %q", code, hdr.Get(HealthVerdictHeader))
	}
	code, hdr := healthPost(t, r, http.MethodPost, msgs, other, "hprof")
	if code != 200 || hdr.Get(HealthVerdictHeader) != other+" hprof" {
		t.Fatalf("its own id answered %d %q", code, hdr.Get(HealthVerdictHeader))
	}
}

// A configured outbound proxy can return a valid Messages body with no direct
// endpoint evidence. Even an exact stamped id/word from it is not proof.
func TestHealthSwitchDoesNotStampAnUnverifiedReply(t *testing.T) {
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("no_proxy", "127.0.0.1")
	hop := newHealthStub(t, "hop")
	hop.forgeVerdict(healthID + " hprof")
	via, err := url.Parse(hop.url)
	if err != nil {
		t.Fatal(err)
	}
	r := newEdgeRig(t, nil, via)
	healthOn(t, r, healthID, "hprof", "http://health-upstream.invalid", "hk")
	code, hdr := healthPost(t, r, http.MethodPost, msgs, healthID, "hprof")
	if code != 200 || hop.count() != 1 || hdr.Get(HealthVerdictHeader) != "" {
		t.Fatalf("an unverified 200 (hop requests %d) answered %d with verdict %q", hop.count(), code, hdr.Get(HealthVerdictHeader))
	}
	if !strings.Contains(r.log.String(), "unverified <- 200") {
		t.Fatal("the response was not judged unverified")
	}
}
