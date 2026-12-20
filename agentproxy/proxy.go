package agentproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/shim"
)

// Options is one session's proxy: fixed for its life, so a session that
// ends takes its proxy with it and the next one starts its own.
type Options struct {
	// Dir holds the picks (the protocol in picks.go); Close removes it.
	Dir string
	// Resolve is where a pick is served; an error leaves the request on the
	// session's own route.
	Resolve func(Pick) (Target, error)
	// ResolveOrigin, when set, re-resolves the session's own endpoint for a
	// request that would go to Origin, so a provider bridge that died and
	// restarted on another port and key is followed instead of the cached dead
	// one. An error keeps the configured Origin.
	ResolveOrigin func() (Target, error)
	// Logf records a routing decision; never a credential.
	Logf func(format string, args ...any)
	// Origin is where a request that names no host goes: the session's own
	// base URL, path included, when it is not first party. nil for an
	// account session.
	Origin *url.URL
	// Upstream is the proxy the session itself was given (its HTTPS_PROXY),
	// which every outbound call and tunnel takes; nil dials directly.
	Upstream *url.URL
	// TLS is the trust outbound calls use: the system's plus the session's
	// own extra CA. nil is Go's default.
	TLS *tls.Config
	// Listen is the address to serve on; "" is a free loopback port.
	Listen string
	// Edge makes this the Remote Control edge's proxy: every inference request
	// is decided by its switch words (edge.go) and Dir is the edge's own agents
	// folder, which Close leaves where it is.
	Edge *Edge
	// Profile is the session's own profile name (empty when none). ConfDir is
	// the ccmorph config directory holding <profile>.conf (defaults to
	// paths.ProfileRoot() when empty).
	Profile string
	ConfDir string
	// Budget enforces per-profile monthly_budget_usd caps at inference entry.
	// When nil and Profile, ConfDir, or Edge is set, Start builds one from
	// ConfDir and quota.MonthSpendUSD.
	Budget         *BudgetGate
	Ticket         *shim.TicketAllowance
	DisableRouting bool
}

// Proxy is one session's agent proxy.
type Proxy struct {
	Options

	ca     *CA
	leafMu sync.Mutex
	leaf   *tls.Certificate
	ln     net.Listener
	srv    *http.Server
	rp     *httputil.ReverseProxy
	budget *BudgetGate
}

// firstParty is where a decrypted api.anthropic.com request goes; a test
// points it at its own server.
var firstParty = &url.URL{Scheme: "https", Host: anthropicHost}

type ctxKey struct{}

type decision struct {
	lease  *shim.Lease
	url    *url.URL
	target *Target
	pick   Pick
	body   []byte
	// The launcher's read of body: decoded, and the coding it came in.
	plain  []byte
	coding coding
	// The edge's decision about the request, and the address the connection
	// that answered was dialled for ("" when none can be read).
	edge   *edgeState
	dialed string
	// Budget enforcement for this inference call: the profile billed by this
	// request and whether response usage should be accumulated into pending
	// spend until disk receipts catch up.
	billedProfile string
	trackBudget   bool
}

// dialedConn is a connection that remembers the address it was dialled for:
// the evidence of which endpoint answered (verdict).
type dialedConn struct {
	net.Conn
	addr string
}

// dialedAddr is the address conn was dialled for, through the TLS layer a
// connection to an https endpoint wears; "" when it is not one this proxy
// dialled to its destination.
func dialedAddr(conn net.Conn) string {
	if tc, ok := conn.(*tls.Conn); ok {
		conn = tc.NetConn()
	}
	if dc, ok := conn.(*dialedConn); ok {
		return dc.addr
	}
	return ""
}

// Start listens on a loopback port and serves until Close.
func Start(ca *CA, o Options) (*Proxy, error) {
	if o.Ticket != nil && o.Edge != nil {
		return nil, fmt.Errorf("a shared edge cannot enforce a per-launch ticket")
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	dir := o.Dir
	leaf, err := ca.Leaf(anthropicHost)
	if err != nil {
		return nil, err
	}
	if dir != "" {
		if err := os.MkdirAll(filepath.Join(dir, "pending"), 0o700); err != nil {
			return nil, err
		}
	}
	listen := o.Listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp4", listen)
	if err != nil {
		return nil, err
	}
	budget := o.Budget
	if budget == nil && (o.Profile != "" || o.ConfDir != "" || o.Edge != nil) {
		budget = NewBudgetGate(o.ConfDir)
	}
	p := &Proxy{Options: o, ca: ca, leaf: leaf, ln: ln, budget: budget}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		return hopFor(o.Upstream, r)
	}
	tr.TLSClientConfig = o.TLS
	tr.ForceAttemptHTTP2 = true
	if o.Ticket != nil {
		tr.DisableKeepAlives = true
	}
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &dialedConn{Conn: c, addr: addr}, nil
	}
	var rt http.RoundTripper = failClosed{next: tr}
	if o.Edge != nil {
		rt = quotaFallback{next: rt, proxy: p}
	}
	p.rp = &httputil.ReverseProxy{
		Transport:     rt,
		FlushInterval: -1, // SSE passes through live
		Rewrite: func(pr *httputil.ProxyRequest) {
			d := pr.In.Context().Value(ctxKey{}).(*decision)
			applyDecision(pr.Out, d)
			if d.lease != nil {
				pr.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: func(r *http.Response) error {
			d := r.Request.Context().Value(ctxKey{}).(*decision)
			var pending func(string, int64, int64, int64, int64)
			if d.trackBudget && p.budget != nil && d.billedProfile != "" {
				prof := d.billedProfile
				pending = func(model string, in, cacheRead, cacheWrite, out int64) {
					p.budget.AddPending(prof, model, in, cacheRead, cacheWrite, out)
				}
			}
			shim.TapUsage(r, d.lease, pending)
			if p.Ticket != nil && r.StatusCode >= 300 && r.StatusCode < 400 {
				r.Header.Del("Location")
			}
			if d.edge != nil {
				if d.edge.asked != "" {
					host, port := hostPort(r.Request.URL)
					miss, line := judge(d.edge, r.StatusCode, r.Request.URL.Path,
						r.Header.Get("anthropic-organization-id") != "", host, port, d.dialed)
					p.Edge.logf("%s", line)
					p.Edge.CountServed(miss, line) // kept without a debug log (GH-977)
				}
				return nil
			}
			if d.target != nil {
				served := r.Request.URL.Host
				if r.Header.Get("anthropic-organization-id") != "" && !d.target.FirstParty() {
					served = "ANTHROPIC (not routed!)"
				}
				p.Logf("agent proxy: <- %d %s via %s served-by=%s", r.StatusCode, r.Request.URL.Path, d.pick.Word, served)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.Logf("agent proxy: %s %s: %v", r.Method, r.URL.Host, err)
			writeAPIError(w, http.StatusBadGateway, "agent proxy: "+r.URL.Host+": "+err.Error())
		},
	}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go p.srv.Serve(ln)
	return p, nil
}

// writeAPIError answers in the shape Anthropic's API does, so the client shows
// the cause instead of a bare status.
func writeAPIError(w http.ResponseWriter, status int, msg string) {
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": msg}})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

// leafFor is the certificate served for api.anthropic.com: minted on first use
// and again when it is within a day of expiring, so a long run never serves a
// stale one.
func (p *Proxy) leafFor(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	p.leafMu.Lock()
	defer p.leafMu.Unlock()
	if p.leaf != nil && p.leaf.Leaf != nil && time.Until(p.leaf.Leaf.NotAfter) > 24*time.Hour {
		return p.leaf, nil
	}
	leaf, err := p.ca.Leaf(anthropicHost)
	if err != nil {
		return nil, err
	}
	p.leaf = leaf
	return leaf, nil
}

// Port is the loopback port the proxy listens on.
func (p *Proxy) Port() int { return p.ln.Addr().(*net.TCPAddr).Port }

// Close stops the proxy and removes its pick dir.
func (p *Proxy) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	p.srv.Shutdown(ctx)
	p.srv.Close()
	if p.Edge == nil { // an edge's agents folder is the router's, and outlives the proxy
		os.RemoveAll(p.Dir)
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	u := *r.URL
	switch {
	case u.IsAbs(): // a plain-HTTP forward-proxy request
	case p.Origin != nil:
		u = *join(p.Origin, r.URL)
	default:
		http.Error(w, "agent proxy: no origin for "+r.URL.Path, http.StatusBadGateway)
		return
	}
	p.forward(w, r, &u)
}

// forward sends one request on: to the agent's pick when its agent has one,
// else where it was going. At the edge every inference request is decided by
// its switch words instead (edge.go).
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, u *url.URL) {
	d := &decision{url: u}
	billable := false
	if p.Ticket != nil {
		path := strings.TrimPrefix(u.Path, originPath(p.Origin))
		var allowed bool
		billable, allowed = shim.GuardedOperation(r.Method, path)
		if !allowed || r.Header.Get("Upgrade") != "" {
			p.Ticket.Deny(w)
			return
		}
	}
	defer func() {
		if d.target != nil && d.target.Release != nil {
			d.target.Release()
		}
	}()
	if p.Edge != nil {
		defer func() {
			if v := recover(); v != nil { // a decision that fails closes the request
				p.Logf("agent proxy: %s %s: %v", r.Method, r.URL.Path, v)
				w.WriteHeader(http.StatusBadGateway)
			}
		}()
		defer func() {
			if d.edge != nil && d.edge.release != nil {
				d.edge.release()
			}
		}()
		if err := p.Edge.decide(r, u, d); err != nil {
			p.Logf("agent proxy: %s %s: %v", r.Method, u.Path, err)
			writeAPIError(w, http.StatusBadGateway, err.Error())
			return
		}
		if d.edge != nil && d.edge.inference {
			d.billedProfile = billingProfile(d.edge.via, p.Profile)
		}
	} else if isInference(strings.TrimPrefix(u.Path, originPath(p.Origin))) {
		if agent := r.Header.Get(AgentHeader); agent != "" && p.Ticket == nil && !p.DisableRouting {
			pick, ok, err := resolveAgentPick(p.Dir, r.Header.Get(SessionHeader), agent, r.Method == http.MethodPost, func() ([]byte, error) { return d.read(r) })
			if err != nil {
				p.Logf("agent proxy: %s %s: %v", r.Method, u.Path, err)
				writeAPIError(w, http.StatusBadGateway, "agent proxy: "+err.Error())
				return
			}
			if ok {
				if err := p.route(r, d, agent, pick); err != nil {
					p.Logf("agent proxy: %s %s: %v", r.Method, u.Path, err)
					writeAPIError(w, http.StatusBadGateway, err.Error())
					return
				}
			}
		}
		if d.pick.Word != "" {
			d.billedProfile = d.pick.Word
		} else {
			d.billedProfile = p.Profile
		}
	}
	if p.Edge == nil && p.Origin != nil && p.ResolveOrigin != nil && d.target == nil &&
		u.Scheme == p.Origin.Scheme && u.Host == p.Origin.Host {
		t, err := p.ResolveOrigin()
		if err != nil {
			p.Logf("agent proxy: session route %s: %v", p.Profile, err)
		} else if t.Base != nil {
			if sameOriginBase(t.Base, p.Origin) && requestCarriesKey(r.Header, t.Key) {
				// Same bridge and credential as the launch: leave the request
				// exactly as it came. Only a moved bridge or changed key takes
				// the refreshed target and its auth.
				if t.Release != nil {
					t.Release()
				}
			} else {
				d.url = join(t.Base, &url.URL{Path: strings.TrimPrefix(u.Path, originPath(p.Origin)), RawQuery: u.RawQuery})
				d.target = &t
				d.pick = Pick{Word: p.Profile}
			}
		}
	}
	if limit, spent, exceeded := p.gateBudget(d, d.billedProfile); exceeded {
		p.Logf("agent proxy: blocked %s %s on %s (monthly budget $%.2f / $%.2f)", r.Method, u.Path, d.billedProfile, spent, limit)
		writeBudgetError(w, d.billedProfile, spent, limit)
		return
	}
	if billable {
		var ok bool
		d.lease, ok = p.Ticket.Acquire()
		if !ok {
			p.Ticket.Deny(w)
			return
		}
	}
	ctx := context.WithValue(r.Context(), ctxKey{}, d)
	if d.edge != nil {
		// Through the session's own proxy the connection is the proxy's, which
		// proves nothing about the endpoint: no evidence is recorded then.
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) {
				if p.Upstream == nil || netroute.Exempt(d.url) {
					d.dialed = dialedAddr(i.Conn)
				}
			}})
	}
	p.rp.ServeHTTP(w, r.WithContext(ctx))
}

// mappedFromHeader tells a loopback shim that the edge proxy already applied
// the profile's single-hop model_map from this key, so chained or swapped maps
// are never applied a second time. Shim strips all x-ccmorph-* headers before
// forwarding upstream, and applyDecision only emits it toward loopback targets.
const mappedFromHeader = "X-CCMorph-Mapped-From"

func applyDecision(out *http.Request, d *decision) {
	out.URL = d.url
	out.Host = d.url.Host
	out.Header.Del(mappedFromHeader)
	if d.target != nil {
		d.target.setAuth(out.Header)
		if d.edge != nil && !d.edge.account && d.edge.served.mappedFrom != "" && netroute.Loopback(d.target.Base) {
			out.Header.Set(mappedFromHeader, d.edge.served.mappedFrom)
		}
	}
	if d.body != nil {
		out.Body = io.NopCloser(bytes.NewReader(d.body))
		out.ContentLength = int64(len(d.body))
		out.Header.Set("Content-Length", strconv.Itoa(len(d.body)))
	}
}

func (p *Proxy) gateBudget(d *decision, profile string) (limit, spent float64, exceeded bool) {
	d.trackBudget = false
	if profile == "" || p.budget == nil {
		return 0, 0, false
	}
	limit, spent, exceeded, err := p.budget.Check(profile)
	if err != nil {
		p.Logf("agent proxy: budget read for %s failed: %v", profile, err)
	}
	if !exceeded && limit > 0 {
		d.trackBudget = true
	}
	return limit, spent, exceeded
}

// failClosed is the transport's last word on the edge's decision: an inference
// request addressed to Anthropic itself goes only under the account word.
type failClosed struct{ next http.RoundTripper }

func (f failClosed) RoundTrip(r *http.Request) (*http.Response, error) {
	if d, ok := r.Context().Value(ctxKey{}).(*decision); ok {
		if err := refuseFirstParty(r.URL, d); err != nil {
			return nil, err
		}
	}
	return f.next.RoundTrip(r)
}

func billingProfile(via, routeProfile string) string {
	switch via {
	case "", "account":
		return ""
	case "route":
		return routeProfile
	default:
		return via
	}
}

func drainResponse(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
	}
}

// quotaFallback wraps failClosed for edge proxies: when a switched profile
// answers 429 (quota exhausted), it puts that profile on cooldown and walks
// the request's fallback chain (other held profiles, ending at the edge's base
// "route", never Anthropic first-party "account").
type quotaFallback struct {
	next  http.RoundTripper
	proxy *Proxy
}

func (q quotaFallback) RoundTrip(r *http.Request) (resp *http.Response, err error) {
	d, _ := r.Context().Value(ctxKey{}).(*decision)
	if d != nil && d.edge != nil && d.edge.release != nil {
		es := d.edge
		defer func() {
			defer es.release()
			if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && es.served.model != "" {
				q.proxy.Edge.pins.set(es.pinKey, es.served, q.proxy.Edge.now())
			}
		}()
	}
	resp, err = q.next.RoundTrip(r)
	if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return resp, err
	}
	if d == nil || d.edge == nil || !d.edge.inference {
		return resp, nil
	}
	tried := map[string]bool{}
	for {
		failed := d.edge.via
		if !isSwitchedProfile(failed) {
			return resp, nil
		}
		tried[failed] = true
		now := q.proxy.Edge.now()
		q.proxy.Edge.noteQuotaBackoff(failed, d.edge.served.model, resp.Header.Get("Retry-After"))
		if !d.edge.decoded {
			return resp, nil
		}
		var lastBlocked *http.Response
		var retryReq *http.Request
		for {
			pin, ok := q.proxy.Edge.nextFallback(d.edge, failed, " (quota fallback)", tried, now, false)
			if !ok {
				if lastBlocked != nil {
					drainResponse(resp)
					return lastBlocked, nil
				}
				return resp, nil
			}
			nextTarget := pin.target
			tried[nextTarget] = true
			billed := billingProfile(nextTarget, q.proxy.Profile)
			if limit, spent, exceeded := q.proxy.gateBudget(d, billed); exceeded {
				q.proxy.Logf("agent proxy: fallback blocked %s %s on %s (monthly budget $%.2f / $%.2f)", r.Method, d.edge.origin.Path, billed, spent, limit)
				lastBlocked, _ = budgetErrorResponse(r, billed, spent, limit)
				continue
			}
			drainResponse(resp)
			var prepErr error
			retryReq, prepErr = q.proxy.Edge.prepareFallback(r, d, pin, billed)
			if prepErr != nil {
				q.proxy.Edge.logf("fallback  %s -> %s failed: %v", failed, nextTarget, prepErr)
				return nil, prepErr
			}
			break
		}
		resp, err = q.next.RoundTrip(retryReq)
		if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
			return resp, err
		}
	}
}

// read buffers the request body as it came (body) and decoded (plain).
func (d *decision) read(r *http.Request) ([]byte, error) {
	if d.plain != nil {
		return d.plain, nil
	}
	wire, whole, err := readUpTo(r, inferenceMax)
	if err != nil {
		return nil, err
	}
	if !whole { // r.Body still sends every byte as it came
		return nil, errTooLarge
	}
	d.body = wire
	d.plain, d.coding, err = decodeBody(wire, r.Header, inferenceMax)
	return d.plain, err
}

// route points the request at pick's target. An error (unreadable body, or an
// unservable strict explicit pick / unresolvable bare tier alias) ends the
// request as a 502 rather than falling back to the session's route.
func (p *Proxy) route(r *http.Request, d *decision, agent string, pick Pick) error {
	plain, err := d.read(r)
	if err != nil {
		return fmt.Errorf("agent proxy: the request body cannot be read: %w", err)
	}
	v, _ := ordjson.Parse(plain)
	obj, _ := v.(*ordjson.Obj)
	if err := checkBoundBody(pick, obj, r.Method, strings.TrimPrefix(d.url.Path, originPath(p.Origin))); err != nil {
		return fmt.Errorf("agent proxy: %w", err)
	}
	t, err := p.Resolve(pick)
	if err != nil {
		if pick.Strict {
			return fmt.Errorf("agent proxy: explicit pick %s cannot be served: %w", pick.Word, err)
		}
		p.Logf("agent proxy: %s cannot be served (%v); the agent stays on the session's route", pick.Word, err)
		return nil
	}
	out, err := rewriteBodyForPick(d.plain, obj, &pick, t, pick.Word == p.Profile, p.Dir, agent)
	if err != nil {
		if t.Release != nil {
			t.Release()
		}
		return err
	}
	if !bytes.Equal(out, d.plain) {
		d.body = encodeBody(out, d.coding)
	}
	outURL := join(t.Base, &url.URL{Path: strings.TrimPrefix(d.url.Path, originPath(p.Origin)), RawQuery: d.url.RawQuery})
	d.url, d.target, d.pick = outURL, &t, pick
	p.Logf("agent proxy: route %s %s via %s", r.Method, outURL.Path, pick.Word)
	return nil
}

// join is the request's path and query under base: a base with a path
// (https://host/anthropic) keeps it in front of /v1/messages.
func join(base, req *url.URL) *url.URL {
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + req.Path
	if req.RawPath != "" {
		u.RawPath = strings.TrimSuffix(base.EscapedPath(), "/") + req.RawPath
	} else {
		u.RawPath = ""
	}
	u.RawQuery = req.RawQuery
	return &u
}

// originPath is the session's own base path, which a routed request leaves
// behind for its target's.
func originPath(o *url.URL) string {
	if o == nil {
		return ""
	}
	return strings.TrimSuffix(o.Path, "/")
}

// sameOriginBase reports whether a and b name the same scheme, host and base path
// (a trailing slash aside), the parts a request's URL is joined under.
func sameOriginBase(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && a.Host == b.Host &&
		strings.TrimSuffix(a.Path, "/") == strings.TrimSuffix(b.Path, "/")
}

// requestCarriesKey reports whether the request already authenticates with key:
// its x-api-key, when present, and its bearer Authorization, when present, both
// name key. A request with neither does not qualify, so the resolved target's
// own auth headers are applied.
func requestCarriesKey(h http.Header, key string) bool {
	if key == "" {
		return false
	}
	seen := false
	if k := h.Get("X-Api-Key"); k != "" {
		if k != key {
			return false
		}
		seen = true
	}
	if a := h.Get("Authorization"); a != "" {
		scheme, tok, ok := strings.Cut(a, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || tok != key {
			return false
		}
		seen = true
	}
	return seen
}

func isInference(path string) bool {
	return path == "/v1/messages" || strings.HasPrefix(path, "/v1/messages/")
}

// hopFor is the proxy hop one intercepted request takes. Model traffic goes to
// the route adapter: that is the point of the edge. Everything else is the
// control plane -- registration, worker events, OAuth -- which the adapter does
// not serve (it answers /v1/code/* with 403 Request not allowed), so it takes
// the machine's own proxy settings instead: the session's egress, or a direct
// dial when none is set. Upstream is the session's ambient HTTPS_PROXY, not a
// profile's explicit route knob, so NO_PROXY and loopback keep their ordinary
// client meaning here.
func hopFor(upstream *url.URL, r *http.Request) (*url.URL, error) {
	if upstream == nil {
		return nil, nil
	}
	if r != nil && r.URL != nil && !isInference(r.URL.Path) {
		if via, err := netroute.EnvProxy(r); err != nil || via != nil {
			return via, err
		}
		return nil, nil
	}
	if r == nil || r.URL == nil || netroute.Exempt(r.URL) {
		return nil, nil
	}
	return upstream, nil
}

// connect answers CONNECT: api.anthropic.com is served here over TLS with the
// CA's certificate; any other host is a tunnel whose bytes are never read.
func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, "443"
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), anthropicHost) && port == "443" {
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		// Bytes the client sent behind the CONNECT are in buf, not the socket.
		if buf.Reader.Buffered() > 0 {
			conn = &bufConn{Conn: conn, r: buf.Reader}
		}
		p.serveTLS(conn)
		return
	}
	up, err := dialTunnel(r.Context(), r.Host, p.Upstream, p.TLS)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	go func() {
		if n := buf.Reader.Buffered(); n > 0 {
			b, _ := buf.Reader.Peek(n)
			up.Write(b)
		}
		io.Copy(up, conn)
		closeWrite(up)
	}()
	io.Copy(conn, up)
	closeWrite(conn)
	conn.Close()
	up.Close()
}

func closeWrite(c net.Conn) {
	if t, ok := c.(interface{ CloseWrite() error }); ok {
		t.CloseWrite()
	}
}

// serveTLS serves the HTTP requests a client sends inside one decrypted
// CONNECT to api.anthropic.com.
func (p *Proxy) serveTLS(raw net.Conn) {
	conn := tls.Server(raw, &tls.Config{GetCertificate: p.leafFor, NextProtos: []string{"http/1.1"}})
	raw.SetDeadline(time.Now().Add(30 * time.Second))
	if conn.Handshake() != nil {
		conn.Close()
		return
	}
	raw.SetDeadline(time.Time{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := *r.URL
			u.Scheme, u.Host = firstParty.Scheme, firstParty.Host
			p.forward(w, r, &u)
		}),
		ReadHeaderTimeout: 5 * time.Minute,
	}
	srv.Serve(&oneConn{conn: conn})
}

// oneConn is a listener that hands out one connection and then ends when that
// connection closes.
type oneConn struct {
	conn net.Conn
	once sync.Once
	done chan struct{}
	mu   sync.Mutex
}

func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.done == nil {
		l.done = make(chan struct{})
	}
	done := l.done
	l.mu.Unlock()
	var c net.Conn
	l.once.Do(func() { c = &closeConn{Conn: l.conn, done: done} })
	if c != nil {
		return c, nil
	}
	<-done
	return nil, net.ErrClosed
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return l.conn.LocalAddr() }

type closeConn struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (c *closeConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.done) })
	return err
}

// dialTunnel reaches addr for a tunnel, through via when the session was
// given a proxy.
func dialTunnel(ctx context.Context, addr string, via *url.URL, trust *tls.Config) (net.Conn, error) {
	var d net.Dialer
	if via != nil && netroute.Exempt(&url.URL{Scheme: "https", Host: addr}) {
		via = nil // NO_PROXY and loopback dial direct, as the transport does
	}
	if via == nil {
		return d.DialContext(ctx, "tcp", addr)
	}
	hostport, secure, err := hop(via)
	if err != nil {
		return nil, err
	}
	c, err := d.DialContext(ctx, "tcp", hostport)
	if err != nil {
		return nil, err
	}
	if secure {
		// The proxy hop trusts what the transport's does: the system's roots
		// plus the session's extra CAs.
		cfg := trust.Clone()
		if cfg == nil {
			cfg = &tls.Config{}
		}
		cfg.ServerName = via.Hostname()
		tc := tls.Client(c, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			c.Close()
			return nil, err
		}
		c = tc
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
	if u := via.User; u != nil {
		pw, _ := u.Password()
		req.SetBasicAuth(u.Username(), pw)
		req.Header.Set("Proxy-Authorization", req.Header.Get("Authorization"))
		req.Header.Del("Authorization")
	}
	if err := req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, &net.OpError{Op: "connect", Net: "tcp", Err: io.ErrUnexpectedEOF}
	}
	if br.Buffered() > 0 {
		return &bufConn{Conn: c, r: br}, nil
	}
	return c, nil
}

// hop is where a tunnel's upstream proxy is dialled: its address with the
// scheme's default port when the URL names none, and whether it speaks TLS.
func hop(via *url.URL) (hostport string, secure bool, err error) {
	hostport = via.Host
	port := ""
	switch strings.ToLower(via.Scheme) {
	case "http":
		port = "80"
	case "https":
		secure, port = true, "443"
	default:
		return "", false, fmt.Errorf("upstream proxy scheme %q is not supported (http or https)", via.Scheme)
	}
	if via.Port() == "" {
		hostport = net.JoinHostPort(via.Hostname(), port)
	}
	return hostport, secure, nil
}

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufConn) Read(b []byte) (int, error) { return c.r.Read(b) }
