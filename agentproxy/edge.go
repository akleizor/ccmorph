package agentproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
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

	logMu    sync.Mutex
	handoffs edgeHandoff
	backoff  edgeBackoff
	pins     loopPins      // each conversation's route for the loop it is in (edgeloop.go)
	served   servedOutcome // the asked-vs-served count of this edge run (edgeserved.go)
}

// NewEdge is an edge that holds nothing yet.
func NewEdge(e *Edge) *Edge {
	if e.Now == nil {
		e.Now = time.Now
	}
	e.handoffs.init(e)
	return e
}

func (e *Edge) now() time.Time { return e.Now() }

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
	b, err := paths.ReadRegularFile(AccountTiersPath(bridge))
	if err != nil {
		return nil
	}
	return stringMap(b)
}

// accountTiers is the account profile's {alias: model}, written beside the
// switch by --switch; none when absent.
func accountTiers(inference string) map[string]string {
	if inference == "" {
		return nil
	}
	return AccountTiers(filepath.Dir(inference))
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
	body       edgeBody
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
	if es.body.decoded || es.body.undecoded != nil {
		return es.body.plain, es.body.undecoded
	}
	wire := d.body
	if wire == nil {
		var whole bool
		var err error
		if wire, whole, err = readUpTo(r, limit); err != nil {
			return nil, errUnread{err}
		} else if !whole {
			es.body.undecoded = errTooLarge
			return nil, errTooLarge
		}
		d.body = wire
	}
	plain, c, err := decodeBody(wire, r.Header, limit)
	if err != nil {
		es.body.undecoded = err
		return nil, err
	}
	es.body.plain, es.body.wire, es.body.coding, es.body.decoded = plain, wire, c, true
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
	if !strict && prior.target != "" && (p == nil || (midLoop(p) && !e.backoff.isBackedOff(prior.target, prior.model, now))) &&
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
	if found && (strict || !e.backoff.isBackedOff(word, p.model, now)) {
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
		rule.tiers, rule.account, rule.family = accountTiers(e.Inference), true, false
		p.base = (&url.URL{Scheme: es.origin.Scheme, Host: es.origin.Host}).String()
	case "route":
		if e.Upstream != nil {
			p.base = e.Upstream.String()
		}
		p.key = e.Key
		rule.tiers, rule.modelMap, rule.isRoute = e.Tiers, e.ModelMap, true
	default:
		ep, ok := e.handoffs.endpoint(e, target)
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
		d.target = &Target{Base: base, Key: pin.key, RecordsUsage: netroute.Loopback(base)}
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
		d.body = encodeBody(ordjson.Marshal(p, false), es.body.coding)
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
		if found && err == nil && !e.backoff.isBackedOff(target, pin.model, now) {
			return pin, true
		}
	}
	return loopPin{}, false
}

// prepareFallback rebuilds a switched-profile inference request from its
// un-mutated plain body so the edge can replay it transparently on target
// (another held fallback profile or the base "route", never "account").
func (e *Edge) prepareFallback(orig *http.Request, d *decision, pin loopPin, billedProfile string) (*http.Request, error) {
	es := d.edge
	d.body = es.body.wire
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
	if netroute.IsFirstPartyHost(u.Hostname()) {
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
