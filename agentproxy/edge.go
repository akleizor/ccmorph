package agentproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelid"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// Edge is the Remote Control edge's side of the proxy: the same proxy as a
// session's agent proxy, run once by `ccmorph-rc <route> --edge` for every
// phone session. A Remote Control session signs in to claude.ai and so talks
// to api.anthropic.com; the edge moves only its inference (/v1/messages) to
// the word that holds for it, and lightens the event uploads the phone
// downloads. Everything it reads is a file `ccmorph-rc` writes beside the
// switch file (Inference):
//
//	inference            the word every host's turns follow: "account", "route"
//	                     or a profile name, read on every turn
//	sessions/<cse id>    one session's own word (--switch --session)
//	account-tiers.json   the account's {alias: model}, for its own turns
//	switch-<profile>.json  a handoff: a profile's endpoint and key, taken within
//	                     a second by the proxy of the edge it names only
//	held.<edge pid>.json   what this proxy holds ({profile: handoff id}, no key)
//	served.<edge pid>.json this edge run's asked-vs-served outcome (edgeserved.go)
//	agents/              the router's picks (picks.go)
//
// A request is decided in this process before any connection is made, so a
// word the proxy cannot serve, a body it cannot read or a decision that
// panics ends as a 502: nothing reaches Anthropic on the account's credential
// unless the account word says so.
type Edge struct {
	// Upstream and Key are the route: where the word "route" (and every word
	// this proxy holds no endpoint for) goes. Tiers is the route's own
	// {alias: model} (the session's env pins them), and ModelMap is its
	// exact-ID {model: model} override map (checked before family-tier pinning).
	Upstream *url.URL
	Key      string
	Tiers    map[string]string
	ModelMap map[string]string
	// Inference is the switch file; everything else is read beside it. "" runs
	// the route only.
	Inference string
	// Parent is the edge's pid (the proxy exits with it) and ParentStarted that
	// process's start, the pair a handoff must name for this proxy to take it.
	Parent        int
	ParentStarted string
	// Log, when set, gets one line per request: method and path only.
	Log io.Writer

	testHook func(stage string) // a test seam: called between a take's steps
	logMu    sync.Mutex
	mu       sync.Mutex // switched and held
	takeMu   sync.Mutex // one take at a time, so held.<pid>.json never loses one
	// heldMu makes each publication of held.<pid>.json one step, its snapshot
	// and its write together, so an older snapshot never lands over a newer.
	// stopped (set under takeMu and heldMu both) ends takes and publications
	// for good: what Stop leaves is final.
	heldMu  sync.Mutex
	stopped bool
	pollers sync.WaitGroup
	ownTag  string
	handoff map[string]endpoint
	held    map[string]any
	backoff map[backoffKey]time.Time // (switched profile, resolved upstream model) -> quota cooldown deadline (protected by mu)
	pins    loopPins                 // each conversation's route for the loop it is in (edgeloop.go)
	served  servedOutcome            // the asked-vs-served count of this edge run (edgeserved.go)
}

// backoffKey scopes a 429 quota cooldown to one resolved upstream model on a
// switched profile (empty model acts as a profile-wide wildcard when a request
// carried no model field).
type backoffKey struct {
	profile string
	model   string
}

// Quota fallback cooldown bounds for a switched profile that answered 429.
// Variables so tests can shorten them.
var (
	fallbackCooldown    = 5 * time.Minute
	minFallbackCooldown = 10 * time.Second
	maxFallbackCooldown = 15 * time.Minute
)

// endpoint is a profile `ccmorph-rc <profile> --switch` brought up beside the edge.
type endpoint struct {
	upstream, key string
	tiers         map[string]string
	modelMap      map[string]string
}

// NewEdge is an edge that holds nothing yet.
func NewEdge(e *Edge) *Edge {
	e.handoff = map[string]endpoint{}
	e.held = map[string]any{}
	e.backoff = map[backoffKey]time.Time{}
	if started, ok := procStarted(os.Getpid()); ok {
		e.ownTag = startTag(started)
	} else {
		e.ownTag = startTag("")
	}
	return e
}

func (e *Edge) bridge() string { return filepath.Dir(e.Inference) }

// AgentsDir is where the router leaves picks for this edge's subagents.
func (e *Edge) AgentsDir() string {
	if e.Inference == "" {
		return ""
	}
	return filepath.Join(e.bridge(), "agents")
}

func (e *Edge) logf(format string, args ...any) {
	if e.Log == nil {
		return
	}
	e.logMu.Lock()
	defer e.logMu.Unlock()
	fmt.Fprintf(e.Log, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

// accountTiers is the account profile's {alias: model}, written beside the
// switch by --switch; none when absent.
func (e *Edge) accountTiers() map[string]string {
	if e.Inference == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(e.bridge(), "account-tiers.json"))
	if err != nil {
		return nil
	}
	return stringMap(b)
}

func stringMap(b []byte) map[string]string {
	var raw map[string]any
	if json.Unmarshal(b, &raw) != nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out
}

// --- handoffs ----------------------------------------------------------------

func (e *Edge) heldPath() string {
	return filepath.Join(e.bridge(), "held."+strconv.Itoa(e.Parent)+".json")
}

// PublishHeld says which handoffs this proxy holds (no key): held.<parent
// pid>.json, replaced whole. --switch waits for its handoff's id here, and
// rc-hosts reads it to see a proxy that restarted and holds nothing. The
// proxy publishes once before it listens (EdgeMain), and after every take.
func (e *Edge) PublishHeld() error {
	if e.Inference == "" || e.Parent == 0 {
		return nil
	}
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	if e.stopped {
		return nil
	}
	e.mu.Lock()
	profiles := make(map[string]any, len(e.held))
	for k, v := range e.held {
		profiles[k] = v
	}
	e.mu.Unlock()
	e.hook("held-snapshot")
	var started any
	if e.ParentStarted != "" {
		started = e.ParentStarted
	}
	b, _ := json.Marshal(map[string]any{"edge": e.Parent, "edge_started": started, "profiles": profiles})
	path := e.heldPath()
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: filepath.Base(path) + ".*.tmp", Data: b, Mode: 0o600})
}

// mine is whether handoff h is for this proxy's own edge: that pid and that start.
func (e *Edge) mine(h map[string]any) bool {
	if e.Parent == 0 {
		return true
	}
	if v, ok := h["edge"]; ok {
		if f, isNum := v.(float64); !isNum || int(f) != e.Parent {
			return false
		}
	}
	if v, ok := h["edge_started"]; ok {
		s, isStr := v.(string)
		if (!isStr && v != nil) || s != e.ParentStarted {
			return false
		}
	}
	return true
}

// handoffEndpoint is the endpoint a parsed handoff carries. Without upstream
// and key there is nothing to route to: such a file holds a credential for
// nothing, and the take removes it without recording.
func handoffEndpoint(h map[string]any) (endpoint, bool) {
	up, ok1 := h["upstream"].(string)
	key, ok2 := h["key"].(string)
	if !ok1 || !ok2 {
		return endpoint{}, false
	}
	tiers := map[string]string{}
	if raw, ok := h["tiers"].(map[string]any); ok {
		for k, v := range raw {
			if s, ok := v.(string); ok {
				tiers[k] = s
			}
		}
	}
	var modelMap map[string]string
	if raw, ok := h["model_map"].(map[string]any); ok && len(raw) > 0 {
		modelMap = map[string]string{}
		for k, v := range raw {
			if s, ok := v.(string); ok {
				modelMap[k] = s
			}
		}
	}
	return endpoint{up, key, tiers, modelMap}, true
}

func parseHandoff(b []byte) map[string]any {
	var h map[string]any
	if json.Unmarshal(b, &h) != nil {
		return nil
	}
	return h
}

// endpoint is the endpoint a profile was brought up with, taking a handoff
// waiting for it first: a new handoff replaces the one held (the profile was
// brought up again).
func (e *Edge) endpoint(profile string) (endpoint, bool) {
	if e.Inference != "" && switchWord.MatchString(profile) {
		e.Take(profile)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ep, ok := e.handoff[profile]
	return ep, ok
}

// Take takes profile's handoff if one waits for this proxy: the file is
// renamed to taken.<pid>.<start tag>.<profile>.json, and what this proxy
// records, holds and removes is the one publication it moved (a publication
// replacing the handoff atomically between the look and the move is the one
// taken, and decides). The record lands before held.<pid>.json names the
// handoff, which is the "taken" --switch waits for, so a profile is never
// acknowledged before it is served. A handoff for another edge is never
// touched; one that routes nothing (does not parse, or lacks upstream or key)
// is removed with no record, whichever edge it claims, so its key is not
// re-polled every half second; one moved and found to be another edge's is
// put back unless a newer stands there.
func (e *Edge) Take(profile string) {
	if e.Inference == "" {
		return
	}
	hand := filepath.Join(e.bridge(), "switch-"+profile+".json")
	taken := filepath.Join(e.bridge(), fmt.Sprintf("taken.%d.%s.%s.json", os.Getpid(), e.ownTag, profile))
	e.takeMu.Lock()
	defer e.takeMu.Unlock()
	if e.stopped {
		return // the proxy is going: a handoff left waiting is --switch's to remove
	}
	b, err := os.ReadFile(hand)
	if err != nil {
		return
	}
	h := parseHandoff(b)
	if _, ok := handoffEndpoint(h); ok && !e.mine(h) {
		return // another edge's proxy is the one --switch waits for
	}
	e.hook("peeked")
	if os.Rename(hand, taken) != nil {
		return // withdrawn, or taken by another proxy: nothing here changed
	}
	defer os.Remove(taken) // the key lives in memory only from here
	e.hook("moved")
	mb, err := os.ReadFile(taken)
	if err != nil {
		return
	}
	moved := parseHandoff(mb)
	ep, ok := handoffEndpoint(moved)
	if !ok {
		return // routes nothing: removed, unrecorded
	}
	if !e.mine(moved) {
		os.Link(taken, hand) // another edge's, moved by a race: back, unless a newer stands
		return
	}
	e.mu.Lock()
	e.handoff[profile] = ep
	e.held[profile] = moved["id"]
	e.clearBackoffLocked(profile) // a fresh handoff starts unblocked
	e.mu.Unlock()
	e.PublishHeld() // an unwritten word never loses the take
}

// takeAll takes every handoff waiting, within a second of its writing, so the
// key never waits on disk for a request (one session's profile may be idle for
// days); --switch waits for this and removes a handoff no proxy took.
func (e *Edge) takeAll() {
	files, _ := filepath.Glob(filepath.Join(paths.GlobQuote(e.bridge()), "switch-*.json"))
	for _, f := range files {
		name := filepath.Base(f)
		e.Take(name[len("switch-") : len(name)-len(".json")])
	}
}

// ownedHeld is whether the held record at path is this proxy's: it names this edge's start.
func (e *Edge) ownedHeld(path string) bool {
	b, err := paths.ReadRegularFile(path) // nonblocking: a FIFO under the name is not ours, and never waited on
	if err != nil {
		return false
	}
	var h map[string]any
	if json.Unmarshal(b, &h) != nil {
		return false
	}
	v := h["edge_started"]
	s, isStr := v.(string)
	if v != nil && !isStr {
		return false
	}
	return s == e.ParentStarted
}

// ForgetHeld removes what this proxy holds when it goes, but only its own
// record, and with it the outcome it kept (served.<pid>.json, the same rule).
// held.<pid>.json is named by the edge's pid, which the OS may have
// given to a replacement edge whose proxy writes its own record there at any
// moment. So the record is moved aside first and checked where it lies: what
// is checked is what is removed, and a record that is not ours goes back,
// unless a newer one stands there already.
func (e *Edge) ForgetHeld() {
	if e.Inference == "" || e.Parent == 0 {
		return
	}
	e.forgetOwned(e.heldPath(), "forget-checked")
	e.forgetOwned(e.servedPath(), "")
}

func (e *Edge) forgetOwned(path, stage string) {
	if !e.ownedHeld(path) {
		return
	}
	if stage != "" {
		e.hook(stage)
	}
	aside := fmt.Sprintf("%s.%d.gone", path, os.Getpid())
	if os.Rename(path, aside) != nil {
		return
	}
	if !e.ownedHeld(aside) {
		os.Link(aside, path)
	}
	os.Remove(aside)
}

// Stop ends this proxy's handoff work for good, before its last cleanup: it
// waits for a take in progress to finish (its taken.* file, which holds a key,
// is gone when it does) and for the pollers Run started (close Run's done
// first), and from then on nothing takes a handoff or writes held.<pid>.json,
// so ForgetHeld after it is the last word.
func (e *Edge) Stop() {
	e.takeMu.Lock()
	e.heldMu.Lock()
	e.stopped = true
	e.heldMu.Unlock()
	e.takeMu.Unlock()
	e.pollers.Wait()
}

// Run takes handoffs every half second and follows its edge: when Parent no
// longer runs it calls stop. Its pollers end when done is closed (Stop waits
// for them). What the proxy holds is published before it listens (EdgeMain).
func (e *Edge) Run(done <-chan struct{}, stop func()) {
	if e.Inference != "" {
		e.pollers.Add(1)
		go func() {
			defer e.pollers.Done()
			t := time.NewTicker(500 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					e.takeAll()
				}
			}
		}()
	}
	if e.Parent > 0 {
		e.pollers.Add(1)
		go func() {
			defer e.pollers.Done()
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-done:
					return
				case <-t.C:
					if proc.Probe(e.Parent) == proc.Gone {
						stop()
						return
					}
				}
			}
		}()
	}
}

// --- deciding a request ------------------------------------------------------

// edgeState is what the edge decided about one request, kept for its reply.
type edgeState struct {
	asked, via  string   // the word the pick set; what routed it (the route after a fallback)
	chain       []string // ordered fallback targets for this request (terminates in "route", or ["account"])
	account     bool     // the account word: a first-party call left on the session's login
	inference   bool     // the request as it came was a first-party inference turn
	origPath    string   // original /v1/messages path before target base-path join
	origQuery   string   // original query string
	reqModel    string   // model from the un-mutated request body (cached once parsed)
	reqModelOK  bool     // true once reqModel has been extracted from plain
	servedModel string   // model actually sent upstream after target tiers/modelMap/pick
	// The body as its sender meant it, decoded once (coding.go), and the coding
	// it came in, so a changed body goes on encoded the same way.
	plain     []byte
	coding    coding
	decoded   bool
	undecoded error // why the body could not be decoded, once that is known
}

// The most of a body the edge reads, on the wire and decoded. The inference
// cap is far above Anthropic's own request limit; an events upload past its
// cap is forwarded untouched, unslimmed. Variables so a test can lower them.
var (
	inferenceMax int64 = 256 << 20
	eventsMax    int64 = 64 << 20
)

// decide is the edge's whole decision about one request, made before any
// connection is: where it goes, whose credential it carries, and what its body
// is. An error ends the request as a 502.
func (e *Edge) decide(r *http.Request, u *url.URL, d *decision) error {
	es := &edgeState{}
	d.edge = es
	first := isFirst(u)
	if !first || !isInference(u.Path) {
		if !first {
			return nil
		}
		e.logf("anthropic %s %s%s", r.Method, u.Hostname(), u.Path)
		if eventsPath.MatchString(u.Path) {
			return e.slimUpload(r, d)
		}
		return nil
	}
	// Whatever is decided below, this is an inference turn: the transport's last
	// check refuses it Anthropic unless the account word was chosen, wherever
	// the path it is sent on leads.
	es.inference = true
	es.origPath, es.origQuery = u.Path, u.RawQuery
	agents := e.AgentsDir()
	if agent := r.Header.Get(AgentHeader); agent != "" && agents != "" {
		if pick, ok := Bound(agents, agent); ok {
			return e.route(r, u, d, pick.Word, " (agent)", pick.Model, pick.Strict)
		}
		if session := r.Header.Get(SessionHeader); HasPending(agents, session) {
			// Its prompt, in the body, may name a pick. A body the edge cannot
			// read may hold one, so it goes nowhere.
			plain, err := e.plainBody(r, d, inferenceMax)
			if err != nil {
				return fmt.Errorf("a pick waits for this session and the request body cannot be read: %w", err)
			}
			if pick, ok := Claim(agents, session, agent, plain, time.Now()); ok {
				return e.route(r, u, d, pick.Word, " (agent)", pick.Model, pick.Strict)
			}
		}
		if pick, ok := Bound(agents, agent); ok { // a parallel first request claimed it
			return e.route(r, u, d, pick.Word, " (agent)", pick.Model, pick.Strict)
		}
	}
	return e.route(r, u, d, "", "", "", false)
}

// errUnread is a body that could not be read off the wire: the request ends.
type errUnread struct{ error }

// plainBody is the body decoded, once, read only up to limit on the wire and
// decoded alike. A longer body is left to go on as it came; an error from the
// wire is an errUnread.
func (e *Edge) plainBody(r *http.Request, d *decision, limit int64) ([]byte, error) {
	es := d.edge
	if es.decoded || es.undecoded != nil {
		return es.plain, es.undecoded
	}
	wire := d.body
	if wire == nil {
		var whole bool
		var err error
		if wire, whole, err = readUpTo(r, limit); err != nil {
			return nil, errUnread{err}
		} else if !whole {
			es.undecoded = errTooLarge
			return nil, errTooLarge
		}
		d.body = wire
	}
	plain, c, err := decodeBody(wire, r.Header, limit)
	if err != nil {
		es.undecoded = err
		return nil, err
	}
	es.plain, es.coding, es.decoded = plain, c, true
	return plain, nil
}

// route sends an inference request where its word says: the agent's pick when
// given (word), else its session's own chain, else the switch chain every host
// shares. When strict is true (an explicit caller pin), no backoff swap,
// quota fallback, or missing-endpoint fallback to the base route is permitted.
func (e *Edge) route(r *http.Request, u *url.URL, d *decision, word, via, model string, strict bool) error {
	es := d.edge
	now := time.Now()
	target := word
	if target == "" {
		// switchChain is the switch file's one owner, shared with the hook's
		// read-only EdgeSessionProfile so both readers answer one question
		// the same way (#1187).
		es.chain, via = switchChain(e.Inference, r.Header.Get(SessionHeader))
		target = es.chain[0]
	} else if len(es.chain) == 0 {
		if strict || word == "route" || word == "account" {
			es.chain = []string{word}
		} else {
			es.chain = []string{word, "route"}
		}
	}
	reqModel := ""
	if !strict && e.hasAnyBackoff() {
		reqModel = e.requestModel(r, d)
		if tm := e.targetModelFor(target, reqModel, model); e.isBackedOff(target, tm, now) {
			if next, ok := e.nextFallback(es.chain, target, nil, reqModel, now); ok {
				e.logf("fallback  %s (%s) backed off; routing %s %s%s to %s", target, tm, r.Method, u.Path, via, next)
				target, model, via = next, "", via+" (quota fallback)"
			}
		}
	}
	if word == "" {
		target, via = e.pinned(r, d, target, via)
	}
	if target == "account" {
		// A legitimate first-party call: left untouched on the session's own
		// login. Only its model may change: a tier the route pinned (fable ->
		// the route's model) is read back to the account's own model for that
		// alias.
		es.asked, es.via, es.account = "account", "account", true
		e.logf("account   %s %s%s", r.Method, u.Path, via)
		rule := modelRule{tiers: e.accountTiers(), routeTiers: e.Tiers}
		model = pickModel(model, rule.tiers, nil)
		if len(rule.tiers) == 0 && model == "" {
			return nil
		}
		return e.rewrite(r, d, func(p *ordjson.Obj) bool { c := rule.setModel(p); return setPick(p, model) || c })
	}
	es.asked = target
	up, key, tiers, modelMap, isRoute := e.Upstream, e.Key, e.Tiers, e.ModelMap, true
	var chosen *endpoint
	if target != "route" {
		if ep, ok := e.endpoint(target); ok {
			chosen = &ep
		} else {
			// Which repair is true depends on the state dir, so lostEndpointNote
			// decides what this line may name (a session's own word is repaired
			// with --session).
			if e.Log != nil && e.Inference != "" {
				session := ""
				if via == " (session)" {
					session = r.Header.Get(SessionHeader)
				}
				e.logf("%s", lostEndpointNote(target, e.bridge(), e.Parent, session, e.ParentStarted))
			}
			if strict {
				return fmt.Errorf("explicit pick %q cannot be served: endpoint is not held by this edge", target)
			}
			// The pick named an endpoint this proxy does not hold: try the next
			// held, non-backed-off fallback in the chain (or base route), without
			// carrying the missing target's model pick.
			target, model = "route", ""
			if fb, ok := e.nextFallback(es.chain, es.asked, nil, reqModel, now); ok && fb != "route" {
				if ep, ok := e.endpoint(fb); ok {
					chosen, target = &ep, fb
				}
			}
		}
	}
	if chosen != nil {
		base, err := url.Parse(chosen.upstream)
		if err != nil {
			return err
		}
		up, key, tiers, modelMap, isRoute = base, chosen.key, chosen.tiers, chosen.modelMap, false
	}
	model = pickModel(model, tiers, modelMap)
	if up == nil || (up.Scheme != "http" && up.Scheme != "https") || up.Hostname() == "" {
		return fmt.Errorf("route upstream is not an http(s) URL: %v", up)
	}
	rule := modelRule{tiers: tiers, routeTiers: e.Tiers, modelMap: modelMap, isRoute: isRoute}
	es.servedModel = ""
	if err := e.rewrite(r, d, func(p *ordjson.Obj) bool {
		if !es.reqModelOK {
			es.reqModel, _ = str(p, "model")
			es.reqModelOK = true
		}
		c := normalizeBody(p, rule)
		if setPick(p, model) {
			c = true
		}
		es.servedModel, _ = str(p, "model")
		return c
	}); err != nil {
		return err
	}
	d.url = join(up, &url.URL{Path: u.Path, RawQuery: u.RawQuery})
	d.target = &Target{Base: up, Key: key, Tiers: tiers}
	es.via = target
	note := ""
	if target != "route" {
		note = " via " + target
	}
	e.logf("route     %s %s%s%s", r.Method, u.Path, note, via)
	return nil
}

// pinned is where this request goes once its conversation's loop is honoured:
// the word as read now (target, via) unless the request continues a tool loop
// that began on another route, which stays there. A new turn takes the word
// held now and pins it. The body is read only when the pin and the word differ.
func (e *Edge) pinned(r *http.Request, d *decision, target, via string) (string, string) {
	session := r.Header.Get(SessionHeader)
	if session == "" {
		return target, via
	}
	key, now := pinKey(session, r.Header.Get(AgentHeader)), time.Now()
	if p, ok := e.pins.get(key, now); ok {
		if p.target == target {
			e.pins.set(key, target, via, now)
			return target, via
		}
		backedOff := false
		if e.hasAnyBackoff() {
			reqModel := e.requestModel(r, d)
			backedOff = e.isBackedOff(p.target, e.targetModelFor(p.target, reqModel, ""), now)
		}
		if !backedOff {
			if plain, err := e.plainBody(r, d, inferenceMax); err == nil {
				if v, perr := ordjson.Parse(plain); perr == nil {
					if o, ok := v.(*ordjson.Obj); ok && midLoop(o) {
						e.pins.set(key, p.target, p.via, now)
						e.logf("loop      %s stays on %s until its next turn (switch to %s waits)", session, p.target, target)
						return p.target, p.via
					}
				}
			}
		}
	}
	e.pins.set(key, target, via, now)
	return target, via
}

func isSwitchedProfile(word string) bool {
	return word != "" && word != "route" && word != "account"
}

func (e *Edge) hasAnyBackoff() bool {
	e.mu.Lock()
	n := len(e.backoff)
	e.mu.Unlock()
	return n > 0
}

func (e *Edge) clearBackoffLocked(profile string) {
	for k := range e.backoff {
		if k.profile == profile {
			delete(e.backoff, k)
		}
	}
}

// requestModel extracts and caches the incoming request's model field without
// modifying the buffered body.
func (e *Edge) requestModel(r *http.Request, d *decision) string {
	es := d.edge
	if es == nil {
		return ""
	}
	if es.reqModelOK {
		return es.reqModel
	}
	es.reqModelOK = true
	plain, err := e.plainBody(r, d, inferenceMax)
	if err != nil || len(plain) == 0 {
		return ""
	}
	if v, perr := ordjson.Parse(plain); perr == nil {
		if o, ok := v.(*ordjson.Obj); ok {
			es.reqModel, _ = str(o, "model")
		}
	}
	return es.reqModel
}

func (e *Edge) resolveEndpointModel(ep endpoint, reqModel, pickOverride string) string {
	if pickOverride != "" {
		return pickModel(pickOverride, ep.tiers, ep.modelMap)
	}
	if reqModel == "" {
		return ""
	}
	rule := modelRule{tiers: ep.tiers, routeTiers: e.Tiers, modelMap: ep.modelMap, family: true}
	if s := rule.served(reqModel); s != "" {
		return s
	}
	return reqModel
}

// targetModelFor resolves the upstream model name that profile will actually
// send for a request carrying reqModel (and optional pickOverride), matching
// Edge.route's rewrite logic so 429 cooldowns are scoped per upstream model.
func (e *Edge) targetModelFor(profile, reqModel, pickOverride string) string {
	if !isSwitchedProfile(profile) || (pickOverride == "" && reqModel == "") {
		return ""
	}
	ep, ok := e.endpoint(profile)
	if !ok {
		return ""
	}
	return e.resolveEndpointModel(ep, reqModel, pickOverride)
}

func (e *Edge) isBackedOffLocked(profile, model string, now time.Time) bool {
	check := func(k backoffKey) bool {
		until, ok := e.backoff[k]
		if !ok {
			return false
		}
		if !now.Before(until) {
			delete(e.backoff, k)
			return false
		}
		return true
	}
	return check(backoffKey{profile: profile, model: model}) ||
		(model != "" && check(backoffKey{profile: profile, model: ""}))
}

// isBackedOff reports whether (profile, model) — or a profile-wide wildcard
// entry with empty model — is inside its 429 quota cooldown window, pruning
// expired entries.
func (e *Edge) isBackedOff(profile, model string, now time.Time) bool {
	if !isSwitchedProfile(profile) {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.isBackedOffLocked(profile, model, now)
}

func parseRetryAfter(hdr string, now time.Time) time.Duration {
	hdr = strings.TrimSpace(hdr)
	d := fallbackCooldown
	if secs, err := strconv.Atoi(hdr); err == nil && secs > 0 {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(hdr); err == nil && t.After(now) {
		d = t.Sub(now)
	}
	if d < minFallbackCooldown {
		return minFallbackCooldown
	}
	if d > maxFallbackCooldown {
		return maxFallbackCooldown
	}
	return d
}

// nextFallback returns the next servable candidate in chain after failed that
// has not been tried yet and is not on 429 cooldown for reqModel. Chains
// terminate in "route", and automatic fallback never returns "account".
func (e *Edge) nextFallback(chain []string, failed string, tried map[string]bool, reqModel string, now time.Time) (string, bool) {
	start := 0
	for i, w := range chain {
		if w == failed {
			start = i + 1
			break
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range chain[start:] {
		if c == "" || c == "account" || c == failed || tried[c] {
			continue
		}
		if c == "route" {
			return c, true
		}
		ep, ok := e.handoff[c]
		if ok && !e.isBackedOffLocked(c, e.resolveEndpointModel(ep, reqModel, ""), now) {
			return c, true
		}
	}
	return "", false
}

// noteQuotaBackoff puts (profile, model) on quota cooldown after a 429.
func (e *Edge) noteQuotaBackoff(profile, model, retryAfter string) {
	now := time.Now()
	d := parseRetryAfter(retryAfter, now)
	e.mu.Lock()
	e.backoff[backoffKey{profile: profile, model: model}] = now.Add(d)
	e.mu.Unlock()
	suffix := ""
	if model != "" {
		suffix = " (" + model + ")"
	}
	e.logf("fallback  %s%s returned 429 (cooldown %s)", profile, suffix, d.Round(time.Second))
}

// prepareFallback rebuilds a switched-profile inference request from its
// un-mutated plain body so the edge can replay it transparently on target
// (another held fallback profile or the base "route", never "account").
func (e *Edge) prepareFallback(orig *http.Request, d *decision, target, billedProfile string) (*http.Request, error) {
	es := d.edge
	if es == nil || !es.decoded {
		return nil, errors.New("fallback request body not buffered")
	}
	if target == "" || target == "account" {
		return nil, fmt.Errorf("refusing fallback target %q", target)
	}
	d.body = nil // rewrite encodes the new body once (changed or original plain)
	if err := e.route(orig, &url.URL{Path: es.origPath, RawQuery: es.origQuery}, d, target, " (quota fallback)", "", false); err != nil {
		return nil, err
	}
	d.dialed = ""
	d.billedProfile = billedProfile
	if session := orig.Header.Get(SessionHeader); session != "" {
		e.pins.set(pinKey(session, orig.Header.Get(AgentHeader)), target, " (quota fallback)", time.Now())
	}
	retry := orig.Clone(orig.Context())
	applyDecision(retry, d)
	return retry, nil
}

// pickModel is the model an agent's pick forces under modelMap and tiers: an
// exact-ID override in modelMap wins first, then a tier pin (so a bare
// opus/sonnet/haiku alias never goes out where a pin exists), without Claude
// Code's `[1m]` context marker.
func pickModel(model string, tiers, modelMap map[string]string) string {
	if model == "" {
		return ""
	}
	if own := mappedModel(model, modelMap); own != "" {
		return own
	}
	if own := pinnedModel(model, tiers); own != "" {
		return own
	}
	return modelid.TrimWindowMarker(model)
}

// setPick names the model outright when an agent's pick does.
func setPick(p *ordjson.Obj, model string) bool {
	if model == "" {
		return false
	}
	if cur, _ := str(p, "model"); cur == model {
		return false
	}
	p.Set("model", model)
	return true
}

// rewrite reads the body, lets change edit it in place, and keeps the result
// as the body to send, encoded as the body came. A body that is not a JSON
// object, or that the edge cannot decode, goes on as it was.
func (e *Edge) rewrite(r *http.Request, d *decision, change func(*ordjson.Obj) bool) error {
	content, err := e.plainBody(r, d, inferenceMax)
	if err != nil {
		var unread errUnread
		if errors.As(err, &unread) {
			return unread.error
		}
		e.logf("body      %s %s sent as it came: %v", r.Method, r.URL.Path, err)
		return nil
	}
	if len(content) == 0 {
		if d.body == nil {
			d.body = []byte{}
		}
		return nil
	}
	v, perr := ordjson.Parse(content)
	if p, ok := v.(*ordjson.Obj); perr == nil && ok && change(p) {
		d.body = encodeBody(ordjson.Marshal(p, false), d.edge.coding)
	} else if d.body == nil {
		d.body = encodeBody(content, d.edge.coding)
	}
	return nil
}

// imageBudget is how long one upload's image work may take, the wait for a
// slot included; an image it has not reached by then goes on as it was.
var imageBudget = 20 * time.Second

// slimUpload lightens an events upload for the phone. Its body is read only up
// to eventsMax, on the wire and decoded alike: a longer one goes on untouched.
// A slimmed body goes on in the coding it came in.
func (e *Edge) slimUpload(r *http.Request, d *decision) error {
	wire, whole, err := readUpTo(r, eventsMax)
	if err != nil {
		return err
	}
	if !whole {
		e.logf("events    over %d bytes: sent as it came", eventsMax)
		return nil
	}
	d.body = wire
	if len(wire) == 0 {
		return nil
	}
	raw, c, err := decodeBody(wire, r.Header, eventsMax)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			e.logf("events    over %d bytes decoded: sent as it came", eventsMax)
		}
		return nil
	}
	v, err := ordjson.Parse(raw)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), imageBudget)
	defer cancel()
	shrink := func(data, mediaType string) (string, string, bool) { return sipsShrink(ctx, data, mediaType) }
	if !slimEvents(v, shrink) {
		return nil
	}
	slim := ordjson.Marshal(v, false)
	d.body = encodeBody(slim, c)
	e.logf("events    %d -> %d bytes", len(raw), len(slim))
	return nil
}

// --- the reply -----------------------------------------------------------------

// reached is whether the connection that answered is the endpoint the request
// was sent to: the same host and the same port. dialed is the address that
// connection was dialled for (host:port as the transport was asked for it), so
// a named upstream is compared by its name, never by the IP it resolved to,
// and a literal (a loopback adapter, an IP upstream) by its address.
func reached(host string, port int, dialed string) bool {
	h, p, err := net.SplitHostPort(dialed)
	if err != nil {
		return false
	}
	if n, err := strconv.Atoi(p); err != nil || n != port {
		return false
	}
	return sameHost(host, h)
}

// sameHost compares two hosts: an IP literal by its address (::1 in any
// spelling), a name as written, case and a final dot aside.
func sameHost(a, b string) bool {
	ia, ib := net.ParseIP(a), net.ParseIP(b)
	if ia != nil || ib != nil {
		return ia != nil && ib != nil && ia.Equal(ib)
	}
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}

// judge answers one turn's reply: whether the turn was a miss (served by
// anything but the endpoint its pick chose) and the log line that says so.
// The line is requested-vs-served, so the profile the pick set must be the
// one that replies, and a turn answered by anything else says so, never a
// quiet success. Anthropic stamps its organization on every response; that is
// the proof of which upstream answered. A routed call must not carry it; an
// account call must. A profile the proxy holds no endpoint for falls back to
// the edge's route, and the reply is then the route's, not the pick's: a miss,
// with the fallback's own warning above it. dialed is the address the
// answering connection was dialled for, "" when there is none to read (the
// turn left through the session's own proxy): a routed turn is then
// "unverified", never a match. The outcome record counts the decision, never
// the line's words (GH-977).
func judge(es *edgeState, status int, path string, firstParty bool, host string, port int, dialed string) (bool, string) {
	served := dialed
	if served == "" {
		served = net.JoinHostPort(host, strconv.Itoa(port))
	}
	var kind, extra, where string
	if es.account {
		kind, where = "account   ", "ANTHROPIC"
		if !firstParty {
			kind, where = "miss      ", served+" (no Anthropic signature)"
		}
	} else {
		if es.via != es.asked {
			extra = " via=" + es.via
		}
		where = served
		if firstParty {
			where = "ANTHROPIC (not routed!)"
		}
		switch {
		case es.via != es.asked || firstParty:
			kind = "miss      "
		case dialed == "":
			kind = "unverified "
		case !reached(host, port, dialed):
			kind = "miss      "
		default:
			kind = "route     "
		}
	}
	return kind == "miss      ", fmt.Sprintf("%s<- %d %s asked=%s%s served-by=%s", kind, status, path, es.asked, extra, where)
}

func hostPort(u *url.URL) (string, int) {
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	}
	return u.Hostname(), port
}

// isFirst is whether u addresses Anthropic's own API: api.anthropic.com, or
// wherever a decrypted request to it is sent (a test points that elsewhere).
func isFirst(u *url.URL) bool {
	if isFirstPartyHost(u.Hostname()) {
		return true
	}
	h, p := hostPort(u)
	fh, fp := hostPort(firstParty)
	return strings.EqualFold(h, fh) && p == fp
}

// refuseFirstParty is the fail-closed rule: an inference request reaches
// Anthropic itself only when the account word says so. Whether it is one is
// what the request was as it came (decide), never only the path it is sent
// on: a base with a path in front (https://api.anthropic.com/gateway) is
// still Anthropic.
func refuseFirstParty(u *url.URL, d *decision) error {
	if d.edge == nil || d.edge.account || !(d.edge.inference || isInference(u.Path)) {
		return nil
	}
	if isFirst(u) {
		return errors.New("an inference request addressed to Anthropic without the account word is refused")
	}
	return nil
}

func (e *Edge) hook(stage string) {
	if e.testHook != nil {
		e.testHook(stage)
	}
}
