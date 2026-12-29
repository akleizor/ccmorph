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

	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// DaemonConfig lets the edge hold gateway route leases from the single
// ccmorph daemon instead of dialing a standalone adapter subprocess. Core,
// StateDir and Profiles locate the daemon; Model is the route's default model
// passed with the lease request (empty when the profile has none).
type DaemonConfig struct {
	Core         string
	CoreVersion  string
	StateDir     string
	Profiles     string
	RouteProfile string
	Model        string
}

// lease is the subset of daemonclient.DaemonLease the edge needs; a nil lease means
// no daemon is in use.
type lease interface {
	Dead() bool
	Close()
}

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
	// Daemon, when set, acquires the route's and switched profiles' upstreams
	// from the single ccmorph daemon (apikey/proxy gateway routes). Nil keeps
	// the provider/direct-endpoint path.
	Daemon *DaemonConfig
	// Log, when set, gets one line per request: method and path only.
	Log io.Writer
	// Now returns the current time for cooldown and loop-pin checks; defaults to time.Now when nil.
	Now func() time.Time

	logMu sync.Mutex
	edgeHandoff
	backoff map[backoffKey]time.Time // (switched profile, resolved upstream model) -> quota cooldown deadline (protected by mu)
	pins    loopPins                 // each conversation's route for the loop it is in (edgeloop.go)
	served  servedOutcome            // the asked-vs-served count of this edge run (edgeserved.go)
}

type edgeHandoff struct {
	testHook func(stage string) // a test seam: called between a take's steps
	mu       sync.Mutex         // switched and held
	takeMu   sync.Mutex         // one take at a time, so held.<pid>.json never loses one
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
	// leaseFn is the lease capability fixed at construction: NewEdge wires it
	// from Daemon when present, and a nil value means this edge cannot lease.
	leaseFn func(ctx context.Context, profile, model string) (string, lease, error)
	// leases are the daemon leases held for the route ("" key) and each
	// switched profile; closed on replacement and in Stop.
	leases     map[string]lease
	routeLease lease
	ctx        context.Context
	cancel     context.CancelFunc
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
	daemon        bool
	model         string
}

// NewEdge is an edge that holds nothing yet.
func NewEdge(e *Edge) *Edge {
	e.handoff = map[string]endpoint{}
	e.held = map[string]any{}
	e.leases = map[string]lease{}
	e.backoff = map[backoffKey]time.Time{}
	e.ctx, e.cancel = context.WithCancel(context.Background())
	if e.leaseFn == nil && e.Daemon != nil {
		e.leaseFn = e.daemonLease
	}
	if started, ok := ProcStarted(os.Getpid()); ok {
		e.ownTag = StartTag(started)
	} else {
		e.ownTag = StartTag("")
	}
	return e
}

func (e *Edge) stopCtx() context.Context {
	e.mu.Lock()
	ctx := e.ctx
	e.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (e *Edge) cancelLeases() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// AcquireRouteLease acquires the daemon lease for the route's own upstream
// when the edge is daemon-backed. It is called once by EdgeMain before the
// proxy starts; nil when the route uses a direct upstream.
func (e *Edge) AcquireRouteLease() (string, error) {
	if e.leaseFn == nil {
		return "", nil
	}
	model := ""
	if e.Daemon != nil {
		model = e.Daemon.Model
	}
	upstream, l, err := e.acquireLease("", model)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	if e.routeLease != nil {
		e.routeLease.Close()
	}
	e.routeLease = l
	e.mu.Unlock()
	return upstream, nil
}

// acquireLease asks this edge's construction-time lease capability for a lease
// on profile (empty means the route profile). Without one it returns a normal
// error so a handoff never panics or publishes held evidence.
func (e *Edge) acquireLease(profile, model string) (string, lease, error) {
	if e.leaseFn == nil {
		return "", nil, errors.New("no daemon lease capability")
	}
	return e.leaseFn(e.stopCtx(), profile, model)
}

func (e *Edge) daemonLease(ctx context.Context, profile, model string) (string, lease, error) {
	if e.Daemon == nil {
		return "", nil, errors.New("no daemon lease capability")
	}
	name := profile
	if name == "" {
		name = e.Daemon.RouteProfile
	}
	if name == "" {
		return "", nil, errors.New("daemon route profile is empty")
	}
	l, ok := daemonclient.AcquireDaemonLeaseContext(ctx, e.Daemon.Core, e.Daemon.CoreVersion, e.Daemon.StateDir, e.Daemon.Profiles, name, model, "subagent", e.Parent, e.Log)
	if !ok {
		return "", nil, fmt.Errorf("daemon lease for %q failed (see %s)", name, daemonclient.DaemonLogPath(e.Daemon.StateDir))
	}
	return "http://127.0.0.1:" + l.Port, l, nil
}

// stopLeases closes every daemon lease this edge holds.
func (e *Edge) stopLeases() {
	e.mu.Lock()
	ls := make([]lease, 0, len(e.leases)+1)
	for _, l := range e.leases {
		ls = append(ls, l)
	}
	if e.routeLease != nil {
		ls = append(ls, e.routeLease)
	}
	e.leases = map[string]lease{}
	e.routeLease = nil
	e.mu.Unlock()
	for _, l := range ls {
		l.Close()
	}
}

func (e *Edge) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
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

// AccountTiers reads the account profile's {alias: model} file beside the RC
// bridge switch; nil when absent.
func AccountTiers(bridge string) map[string]string {
	if bridge == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(bridge, "account-tiers.json"))
	if err != nil {
		return nil
	}
	return stringMap(b)
}

// accountTiers is the account profile's {alias: model}, written beside the
// switch by --switch; none when absent.
func (e *Edge) accountTiers() map[string]string {
	if e.Inference == "" {
		return nil
	}
	return AccountTiers(e.bridge())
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
	daemon, _ := h["daemon"].(bool)
	model, _ := h["model"].(string)
	return endpoint{upstream: up, key: key, tiers: tiers, modelMap: modelMap, daemon: daemon, model: model}, true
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
	var replaced lease
	if ep.daemon {
		// A daemon-backed handoff acquires its own lease on the long-lived
		// edge process; the prewarmed lease from --switch only made this fast.
		upstream, l, err := e.acquireLease(profile, ep.model)
		if err != nil {
			e.logf("handoff %s: %v", profile, err)
			return
		}
		ep.upstream = upstream
		e.mu.Lock()
		replaced = e.leases[profile]
		e.leases[profile] = l
		e.mu.Unlock()
	}
	e.mu.Lock()
	e.handoff[profile] = ep
	e.held[profile] = moved["id"]
	e.clearBackoffLocked(profile) // a fresh handoff starts unblocked
	e.mu.Unlock()
	if replaced != nil {
		replaced.Close()
	}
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
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.takeMu.Lock()
	e.heldMu.Lock()
	e.stopped = true
	e.heldMu.Unlock()
	e.takeMu.Unlock()
	e.pollers.Wait()
	e.stopLeases()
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
	asked, via string   // the word the pick set; what routed it (the route after a fallback)
	chain      []string // ordered fallback targets for this request
	account    bool     // the account word: a first-party call left on the session's login
	inference  bool     // the request as it came was a first-party inference turn
	reqModel   string   // model from the un-mutated request body (cached once parsed)
	served     loopPin  // resolved producer for a successful response to publish
	prior      loopPin  // last successful producer, if known
	origin     *url.URL
	session    string
	agent      string
	pick       Pick
	pinKey     string
	release    func()
	edgeBody
}

type edgeBody struct {
	// The body as its sender meant it, decoded once (coding.go), and the coding
	// it came in, so a changed body goes on encoded the same way.
	plain     []byte
	wire      []byte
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
	es.origin = u
	es.agent = r.Header.Get(AgentHeader)
	if session := r.Header.Get(SessionHeader); session != "" {
		es.session = session
		es.pinKey = pinKey(session, es.agent)
		if r.Method == http.MethodPost && u.Path == "/v1/messages" {
			var err error
			es.release, err = e.pins.begin(r.Context(), es.pinKey)
			if err != nil {
				return err
			}
		}
		es.prior, _ = e.pins.get(es.pinKey, e.now())
	}
	pick, ok, err := resolveAgentPick(e.AgentsDir(), es.session, es.agent, true, func() ([]byte, error) { return e.plainBody(r, d, inferenceMax) })
	if err != nil {
		return err
	}
	if ok {
		return e.route(r, d, pick, " (agent)")
	}
	return e.route(r, d, Pick{}, "")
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
	es.plain, es.wire, es.coding, es.decoded = plain, wire, c, true
	return plain, nil
}

// route resolves the current preference, then honors the producer of an
// unfinished tool loop before writing any destination-specific fields. When
// pick.Strict is true (an explicit caller pin), no backoff swap, quota
// fallback, or missing-endpoint fallback to another target is permitted.
func (e *Edge) route(r *http.Request, d *decision, pick Pick, via string) error {
	es := d.edge
	es.pick = pick
	word, model, strict := pick.Word, pick.Model, pick.Strict
	word, via, es.chain = e.routeChain(es.session, word, via, strict)
	now := e.now()
	p, err := e.inferenceBody(r, d)
	if err != nil {
		return err
	}
	if err := checkBoundBody(pick, p, r.Method, es.origin.Path); err != nil {
		return err
	}
	if p != nil {
		es.reqModel, _ = str(p, "model")
	}
	candidate, asked, err := e.resolveRoute(es, word, via, model, now)
	prior := es.prior
	if !strict && prior.target != "" && (p == nil || (midLoop(p) && !e.isBackedOff(prior.target, prior.model, now))) &&
		(err != nil || prior.producer != candidate.producer) {
		e.logf("loop      stays on %s until its next turn (switch to %s waits)", prior.target, word)
		candidate, asked, err = prior, prior.target, nil
	}
	if err != nil {
		return err
	}
	return e.applyRoute(r.Method, d, p, asked, candidate)
}

func (e *Edge) routeChain(session, word, via string, strict bool) (string, string, []string) {
	chain, source := switchChain(e.Inference, session)
	if word == "" {
		return chain[0], source, chain
	}
	if !strict && isSwitchedProfile(word) {
		if chain[0] == "account" {
			// A missing agent pick can rejoin its explicitly selected account.
			// A quota retry still cannot fall back to first-party billing.
			return word, via, []string{word, "account", "route"}
		}
		return word, via, []string{word, "route"}
	}
	return word, via, []string{word}
}

// resolveRoute takes one endpoint snapshot and applies the same model rule for
// cooldown lookup, loop comparison, and the model sent on the wire.
func (e *Edge) resolveRoute(es *edgeState, word, via, model string, now time.Time) (loopPin, string, error) {
	strict := es.pick.Strict
	p, found, err := e.resolveProducer(es, word, via, model)
	if err != nil {
		return p, word, err
	}
	if found && (strict || !e.isBackedOff(word, p.model, now)) {
		return p, word, nil
	}
	if !found && e.Log != nil && e.Inference != "" {
		session := ""
		if via == " (session)" {
			session = es.session
		}
		e.logf("%s", lostEndpointNote(word, e.bridge(), e.Parent, session, e.ParentStarted))
	}
	if !found && strict {
		return p, word, fmt.Errorf("explicit pick %q cannot be served: endpoint is not held by this edge", word)
	}
	next, ok := e.nextFallback(es, word, via, nil, now, !found)
	if !ok && found {
		return p, word, nil // let the selected profile report its own quota error
	}
	if !ok {
		next, _, err = e.resolveProducer(es, "route", via, "")
		return next, word, err
	}
	asked := word
	if found {
		e.logf("fallback  %s (%s) backed off; routing to %s", word, p.model, next.target)
		asked, next.via = next.target, via+" (quota fallback)"
	}
	return next, asked, nil
}

func (e *Edge) resolveProducer(es *edgeState, target, via, pick string) (loopPin, bool, error) {
	p := loopPin{producer: producer{target: target}, via: via}
	rule := modelRule{routeTiers: e.Tiers, family: true}
	switch target {
	case "account":
		rule.tiers, rule.account, rule.family = e.accountTiers(), true, false
		p.base = (&url.URL{Scheme: es.origin.Scheme, Host: es.origin.Host}).String()
	case "route":
		if e.Upstream != nil {
			p.base = e.Upstream.String()
		}
		p.key = e.Key
		rule.tiers, rule.modelMap, rule.isRoute = e.Tiers, e.ModelMap, true
	default:
		ep, ok := e.endpoint(target)
		if !ok {
			return p, false, nil
		}
		p.base, p.key = ep.upstream, ep.key
		rule.tiers, rule.modelMap = ep.tiers, ep.modelMap
	}
	spec := TargetSpec{FirstParty: target == "account" || isFirstPartyBase(p.base), Tiers: rule.tiers, ModelMap: rule.modelMap}
	var err error
	p.model, err = spec.resolveExplicit(Pick{Word: target, Model: pick, Strict: es.pick.Strict}, es.reqModel, true)
	if err != nil {
		return p, true, err
	}
	if pick != "" {
		if k, exact := spec.exactOverrideKey(pick); exact != "" && p.model == exact {
			p.mappedFrom = k
		}
	}
	if p.model == "" {
		p.model = rule.served(es.reqModel)
		if asked := modelid.TrimWindowMarker(es.reqModel); mappedModel(asked, rule.modelMap) != "" {
			p.mappedFrom = asked
		}
		if p.model == "" && es.reqModel != "" {
			if target == "account" {
				return p, true, errors.New("the account has no model configured for the requested route tier")
			}
			p.model = modelid.TrimWindowMarker(es.reqModel)
		}
	}
	return p, true, nil
}

func isFirstPartyBase(base string) bool {
	u, err := url.Parse(base)
	return err == nil && isFirst(u)
}

func (e *Edge) applyRoute(method string, d *decision, p *ordjson.Obj, asked string, pin loopPin) error {
	es := d.edge
	u := es.origin
	base, err := url.Parse(pin.base)
	if err != nil {
		return errors.New("route upstream is not a valid URL")
	}
	if (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" {
		return errors.New("route upstream is not an http(s) URL")
	}
	es.asked, es.via, es.account = asked, pin.target, pin.target == "account"
	if es.account {
		d.url, d.target = join(base, u), nil
		d.url.RawPath = u.RawPath
		e.logf("account   %s %s%s", method, u.Path, pin.via)
	} else {
		d.url = join(base, u)
		d.target = &Target{Base: base, Key: pin.key}
		note := ""
		if pin.target != "route" {
			note = " via " + pin.target
		}
		e.logf("route     %s %s%s%s", method, u.Path, note, pin.via)
	}
	es.served = loopPin{}
	if p != nil {
		e.applyRouteBody(d, p, pin)
	}
	return nil
}

func (e *Edge) applyRouteBody(d *decision, p *ordjson.Obj, pin loopPin) {
	es := d.edge
	changed := setPick(p, pin.model)
	switched := es.prior.target != "" && es.prior.producer != pin.producer &&
		!(es.account && es.prior.target == "account")
	msgs := list(p, "messages")
	forkCross, switched := e.routeHistory(es, pin, len(msgs), switched)
	pin.forkCross = forkCross
	pin.mixedHistory = es.prior.mixedHistory || switched
	if switched {
		changed = stripThinking(p, true) || changed
	}
	var filter func(*ordjson.Obj) bool
	if es.account && !switched {
		filter = stripForeignThinking
	}
	changed = applyForkPortability(p, e.AgentsDir(), es.agent, &es.pick, !switched && forkCross, filter) || changed
	if !es.account {
		changed = makePortable(p, false) || changed
	}
	if changed {
		d.body = encodeBody(ordjson.Marshal(p, false), es.coding)
	}
	es.served = pin
}

func (e *Edge) routeHistory(es *edgeState, pin loopPin, messageCount int, switched bool) (bool, bool) {
	forkCross := es.prior.forkCross
	if es.prior.target == "" && es.agent != "" && messageCount > 1 {
		parentPin, hasParent := e.pins.get(pinKey(es.session, ""), e.now())
		if hasParent {
			forkCross = parentPin.mixedHistory || (parentPin.producer != pin.producer && !(es.account && parentPin.target == "account"))
		} else if es.pick.Word != "" {
			forkCross = true
		}
		// Only set switched = true when no ForkPrefix bounds the inherited
		// history; bounded forks use stripThinkingPrefix below so Turn 2+
		// keeps the fork's own signatures even if es.prior expired.
		if !switched && forkCross && es.pick.ForkPrefix == 0 {
			switched = true
		}
	}
	return forkCross, switched
}

func isSwitchedProfile(word string) bool {
	return word != "" && word != "route" && word != "account"
}

func (e *Edge) clearBackoffLocked(profile string) {
	for k := range e.backoff {
		if k.profile == profile {
			delete(e.backoff, k)
		}
	}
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

// nextFallback takes the first usable candidate after failed. Only recovery
// from a missing endpoint may rejoin an explicitly selected account.
func (e *Edge) nextFallback(es *edgeState, failed, via string, tried map[string]bool, now time.Time, missing bool) (loopPin, bool) {
	start := 0
	for i, w := range es.chain {
		if w == failed {
			start = i + 1
			break
		}
	}
	for _, target := range es.chain[start:] {
		if target == failed || tried[target] || (target == "account" && !missing) {
			continue
		}
		pin, found, err := e.resolveProducer(es, target, via, "")
		if found && err == nil && !e.isBackedOff(target, pin.model, now) {
			return pin, true
		}
	}
	return loopPin{}, false
}

// noteBackoff puts (profile, model) — or the whole profile when model is empty —
// on cooldown after a fallback-triggering status (429 quota/balance or 402).
func (e *Edge) noteBackoff(profile, model, retryAfter string, status int) {
	now := e.now()
	d := parseRetryAfter(retryAfter, now)
	e.mu.Lock()
	e.backoff[backoffKey{profile: profile, model: model}] = now.Add(d)
	e.mu.Unlock()
	suffix := ""
	if model != "" {
		suffix = " (" + model + ")"
	}
	e.logf("fallback  %s%s returned %d (cooldown %s)", profile, suffix, status, d.Round(time.Second))
}

// prepareFallback rebuilds a switched-profile inference request from its
// un-mutated plain body so the edge can replay it transparently on target
// (another held fallback profile or the base "route", never "account").
func (e *Edge) prepareFallback(orig *http.Request, d *decision, pin loopPin, billedProfile string) (*http.Request, error) {
	es := d.edge
	d.body = es.wire
	p, err := e.inferenceBody(orig, d)
	if err != nil {
		return nil, err
	}
	if pin.target == "" || pin.target == "account" {
		return nil, fmt.Errorf("refusing fallback target %q", pin.target)
	}
	if err := e.applyRoute(orig.Method, d, p, pin.target, pin); err != nil {
		return nil, err
	}
	d.dialed = ""
	d.billedProfile = billedProfile
	retry := orig.Clone(orig.Context())
	applyDecision(retry, d)
	return retry, nil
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

// inferenceBody decodes the original body for routing. An opaque body cannot prove
// a turn boundary or publish a pin.
func (e *Edge) inferenceBody(r *http.Request, d *decision) (*ordjson.Obj, error) {
	content, err := e.plainBody(r, d, inferenceMax)
	if err != nil {
		var unread errUnread
		if errors.As(err, &unread) {
			return nil, unread.error
		}
		e.logf("body      %s %s sent as it came: %v", r.Method, r.URL.Path, err)
		return nil, nil
	}
	v, err := ordjson.Parse(content)
	if err != nil {
		return nil, nil
	}
	p, _ := v.(*ordjson.Obj)
	return p, nil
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
	if IsFirstPartyHost(u.Hostname()) {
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
