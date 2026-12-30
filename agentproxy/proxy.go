package agentproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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
	// Logf records a routing decision; never a credential.
	Logf func(format string, args ...any)
	// Origin is where a request that names no host goes: the session's own
	// base URL, path included, when it is not first party. nil for an
	// account session.
	Origin *url.URL
	// OriginRecordsUsage reports that the session's own Origin endpoint
	// already persists its own schema-1 usage receipts (a local gateway shim
	// with UsageSidecar). When false and Profile is set, Proxy writes wire
	// receipts for unrouted inference turns served directly by Origin.
	OriginRecordsUsage bool
	// OriginFunc resolves the session's current origin URL when its gateway
	// listener can move across daemon restarts. When stale is nil it returns
	// the current origin (re-acquiring only if the held lease is already dead);
	// when stale is non-nil (after a dial failure to stale) it refreshes if
	// the cached origin still points to stale.Host.
	OriginFunc func(stale *url.URL) (*url.URL, error)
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
	// Dir is the active picks directory exposed to the launcher.
	Dir  string
	opts Options

	serveLog           func(string, ...any)
	ca                 *CA
	leafMu             sync.Mutex
	leaf               *tls.Certificate
	ln                 net.Listener
	srv                *http.Server
	rp                 *httputil.ReverseProxy
	budget             *BudgetGate
	warmDone           <-chan struct{}
	tunnels            tunnelTracker
	shutdownTimeout    time.Duration
	releaseJoinTimeout time.Duration
	active             sync.WaitGroup
}

// firstParty is where a decrypted api.anthropic.com request goes; a test
// points it at its own server.
var firstParty = &url.URL{Scheme: "https", Host: anthropicHost}

type ctxKey struct{}

type decision struct {
	lease  *shim.Lease
	url    *url.URL
	origin *url.URL // session origin resolved for this request
	reqURL *url.URL // original relative request URL before joining origin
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
	// Budget enforcement and wire usage accounting for this inference call:
	// the profile billed by this request, whether response usage should be
	// accumulated into pending spend until disk receipts catch up, and the
	// request metadata carried onto wire receipts when no downstream shim
	// records the response.
	billedProfile string
	trackBudget   bool
	receipt       decisionReceipt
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
	serveLog := o.Logf
	if serveLog == nil {
		serveLog = log.Printf
		o.Logf = func(string, ...any) {}
	}
	leaf, err := ca.Leaf(anthropicHost)
	if err != nil {
		return nil, err
	}
	if err := preparePickDir(o.Dir); err != nil {
		return nil, err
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
	p := &Proxy{
		Dir: o.Dir, opts: o, serveLog: serveLog, ca: ca, leaf: leaf, ln: ln, budget: budget,
		tunnels:         tunnelTracker{rawConns: newRawConns()},
		shutdownTimeout: proxyShutdownTimeout, releaseJoinTimeout: proxyReleaseJoinTimeout,
	}
	p.rp = p.reverseProxy()
	p.srv = netroute.NewServer(http.Handler(p), 30*time.Second)
	p.tunnels.serving.Go(func() { serveProxyHTTP(p.srv, ln, serveLog) })
	if o.Budget == nil && p.budget != nil && o.Profile != "" {
		p.warmDone = p.budget.Warm(o.Profile)
	}
	return p, nil
}

func preparePickDir(dir string) error {
	if dir == "" {
		return nil
	}
	return os.MkdirAll(filepath.Join(dir, "pending"), 0o700)
}

func serveProxyHTTP(srv *http.Server, ln net.Listener, logf func(string, ...any)) {
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logf("agent proxy: serve failed: %v", err)
	}
}

const (
	proxyShutdownTimeout    = 2 * time.Second
	proxyReleaseJoinTimeout = 15 * time.Second
)

func shutdownProxyHTTP(ctx context.Context, srv *http.Server) {
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}

func (p *Proxy) reverseProxy() *httputil.ReverseProxy {
	o := p.opts
	tr := proxyTransport(o.Upstream, o.TLS)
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
	var rt idleTransport = failClosed{Transport: tr}
	if o.Ticket == nil && (o.OriginFunc != nil || o.Resolve != nil) {
		rt = originRetry{idleTransport: rt, proxy: p}
	}
	if o.Edge != nil {
		rt = quotaFallback{idleTransport: rt, proxy: p}
	}
	return &httputil.ReverseProxy{
		Transport:     rt,
		FlushInterval: -1, // SSE passes through live
		Rewrite: func(pr *httputil.ProxyRequest) {
			d := pr.In.Context().Value(ctxKey{}).(*decision)
			applyDecision(pr.Out, d)
			if d.lease != nil {
				pr.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: p.modifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.opts.Logf("agent proxy: %s %s: %v", r.Method, r.URL.Host, err)
			writeAPIError(w, "agent proxy: "+r.URL.Host+": "+err.Error())
		},
	}
}

func (p *Proxy) modifyResponse(r *http.Response) error {
	d := r.Request.Context().Value(ctxKey{}).(*decision)
	p.budget.tapUsage(r, d.lease, d.trackBudget, d.billedProfile, p.wireReceipt(d))
	if isFallbackStatus(r.StatusCode) && !shim.RetryForbidden(r.Header) {
		peekBalanceExhausted(r)
	}
	if p.opts.Ticket != nil && r.StatusCode >= 300 && r.StatusCode < 400 {
		r.Header.Del("Location")
	}
	if d.edge != nil {
		if d.edge.asked != "" {
			host, port := hostPort(r.Request.URL)
			miss, line := judge(d.edge, r.StatusCode, r.Request.URL.Path,
				r.Header.Get("anthropic-organization-id") != "", host, port, d.dialed)
			p.opts.Edge.logf("%s", line)
			p.opts.Edge.CountServed(miss, line) // kept without a debug log (GH-977)
		}
		return nil
	}
	if d.target != nil {
		served := r.Request.URL.Host
		if r.Header.Get("anthropic-organization-id") != "" && !d.target.FirstParty() {
			served = "ANTHROPIC (not routed!)"
		}
		p.opts.Logf("agent proxy: <- %d %s via %s served-by=%s", r.StatusCode, r.Request.URL.Path, d.pick.Word, served)
	}
	return nil
}

// writeAPIError answers in the shape Anthropic's API does, so the client shows
// the cause instead of a bare status.
func writeAPIError(w http.ResponseWriter, msg string) {
	writeJSONError(w, http.StatusBadGateway, compactErrorJSON("api_error", msg))
}

// compactErrorJSON preserves the proxy and budget error envelope's key order.
func compactErrorJSON(kind, msg string) []byte {
	b, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": msg}})
	return b
}

func writeJSONError(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(payload)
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
	p.tunnels.closeOnce.Do(func() {
		p.shutdown()
		if p.warmDone != nil {
			<-p.warmDone
		}
		if p.opts.Edge == nil { // an edge's agents folder is the router's, and outlives the proxy
			os.RemoveAll(p.Dir)
		}
	})
}

func (p *Proxy) shutdown() {
	tunnels := p.tunnels.stop()
	// The listener and all tunnels share one shutdown deadline.
	ctx, cancel := context.WithTimeout(context.Background(), p.shutdownTimeout)
	defer cancel()
	var shuttingDown sync.WaitGroup
	for srv, ln := range tunnels {
		shuttingDown.Go(func() {
			shutdownProxyHTTP(ctx, srv)
			// Serve may not have started yet (e.g. during the TLS handshake).
			_ = ln.Close()
		})
	}
	shutdownProxyHTTP(ctx, p.srv)
	_ = p.ln.Close()
	shuttingDown.Wait()
	p.tunnels.serving.Wait()

	done := make(chan struct{})
	go func() {
		p.active.Wait()
		close(done)
	}()
	joinCtx, cancelJoin := context.WithTimeout(context.Background(), p.releaseJoinTimeout)
	defer cancelJoin()
	select {
	case <-done:
	case <-joinCtx.Done():
	}
	if p.rp != nil {
		p.rp.Transport.(idleTransport).CloseIdleConnections()
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	u := *r.URL
	origin := p.opts.Origin
	var reqURL *url.URL
	switch {
	case u.IsAbs(): // a plain-HTTP forward-proxy request
	default:
		if p.opts.OriginFunc != nil {
			cur, err := p.opts.OriginFunc(nil)
			if err != nil {
				p.opts.Logf("agent proxy: %s %s: %v", r.Method, r.URL.Path, err)
				writeAPIError(w, "agent proxy: "+err.Error())
				return
			}
			if cur != nil {
				origin = cur
			}
		}
		if origin == nil {
			http.Error(w, "agent proxy: no origin for "+r.URL.Path, http.StatusBadGateway)
			return
		}
		reqURL = r.URL
		u = *join(origin, r.URL)
	}
	p.forward(w, r, &u, origin, reqURL)
}

// admit seals handler admission before shutdown waits for the active set.
func (p *Proxy) admit() bool {
	p.tunnels.mu.Lock()
	defer p.tunnels.mu.Unlock()
	if p.tunnels.closed {
		return false
	}
	p.active.Add(1)
	return true
}

// forward sends one request on: to the agent's pick when its agent has one,
// else where it was going. At the edge every inference request is decided by
// its switch words instead (edge.go).
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, u, origin, reqURL *url.URL) {
	if !p.admit() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer p.active.Done()

	d := &decision{url: u, origin: origin, reqURL: reqURL}
	billable, allowed := p.allowTicketOperation(w, r, d)
	if !allowed {
		return
	}
	defer func() {
		if d.target != nil && d.target.Release != nil {
			d.target.Release()
		}
	}()
	if p.opts.Edge != nil {
		defer func() {
			if v := recover(); v != nil { // a decision that fails closes the request
				p.opts.Logf("agent proxy: %s %s: %v", r.Method, r.URL.Path, v)
				w.WriteHeader(http.StatusBadGateway)
			}
		}()
		defer func() {
			if d.edge != nil && d.edge.release != nil {
				d.edge.release()
			}
		}()
		if !p.decideEdgeRequest(w, r, d) {
			return
		}
	} else if isInference(strings.TrimPrefix(u.Path, originPath(d.origin))) {
		if !p.routeInference(w, r, u, d) {
			return
		}
	}
	if p.rejectOverBudget(w, r, d) {
		return
	}
	if billable {
		var ok bool
		d.lease, ok = p.opts.Ticket.Acquire()
		if !ok {
			p.opts.Ticket.Deny(w)
			return
		}
	}
	p.forwardDecision(w, r, d)
}

func (p *Proxy) allowTicketOperation(w http.ResponseWriter, r *http.Request, d *decision) (billable, allowed bool) {
	if p.opts.Ticket == nil {
		return false, true
	}
	path := strings.TrimPrefix(d.url.Path, originPath(d.origin))
	billable, allowed = shim.GuardedOperation(r.Method, path)
	if !allowed || r.Header.Get("Upgrade") != "" {
		p.opts.Ticket.Deny(w)
		return false, false
	}
	return billable, true
}

func (p *Proxy) decideEdgeRequest(w http.ResponseWriter, r *http.Request, d *decision) bool {
	u := d.url
	if err := p.opts.Edge.decide(r, u, d); err != nil {
		p.opts.Logf("agent proxy: %s %s: %v", r.Method, u.Path, err)
		writeAPIError(w, err.Error())
		return false
	}
	if d.edge != nil && d.edge.inference {
		d.billedProfile = billingProfile(d.edge.via, p.opts.Profile)
		d.receipt.tags = headerReceiptTags(r.Header)
	}
	return true
}

func (p *Proxy) forwardDecision(w http.ResponseWriter, r *http.Request, d *decision) {
	ctx := context.WithValue(r.Context(), ctxKey{}, d)
	if d.edge != nil {
		// Through the session's own proxy the connection is the proxy's, which
		// proves nothing about the endpoint: no evidence is recorded then.
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) {
				if p.opts.Upstream == nil || netroute.Exempt(d.url) {
					d.dialed = dialedAddr(i.Conn)
				}
			}})
	}
	serveTrackedUpgrade(p.rp, &p.tunnels.rawConns, w, r.WithContext(ctx))
}

// serveTrackedUpgrade gives upgraded sockets a lifetime that the server can
// end and join. Ordinary HTTP requests keep net/http's graceful shutdown.
func serveTrackedUpgrade(rp *httputil.ReverseProxy, conns *rawConns, w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Upgrade") == "" {
		rp.ServeHTTP(w, r)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(conns.shutdownCtx, cancel)
	defer cancel()
	defer stop()

	// ReverseProxy closes the backend in a goroutine. Join the same close
	// here so the server's handler wait includes closing the upstream socket.
	var closeBackend func() error
	defer func() {
		if closeBackend != nil {
			_ = closeBackend()
		}
	}()
	proxy := *rp
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.StatusCode == http.StatusSwitchingProtocols {
			if body, ok := resp.Body.(io.ReadWriteCloser); ok {
				closeBackend = sync.OnceValue(body.Close)
				resp.Body = &trackedUpgradeBody{ReadWriteCloser: body, closeOnce: closeBackend}
			}
		}
		return rp.ModifyResponse(resp)
	}
	proxy.ServeHTTP(&upgradeTracker{ResponseWriter: w, conns: conns}, r.WithContext(ctx))
}

type upgradeTracker struct {
	http.ResponseWriter
	conns *rawConns
}

func (w *upgradeTracker) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *upgradeTracker) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *upgradeTracker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	tracked := &trackedUpgradeConn{Conn: conn}
	tracked.closeOnce = sync.OnceValue(func() error {
		err := conn.Close()
		w.conns.removeRaw(tracked)
		return err
	})
	if !w.conns.addRaw(tracked) {
		_ = tracked.Close()
		return nil, nil, net.ErrClosed
	}
	return tracked, rw, nil
}

type trackedUpgradeConn struct {
	net.Conn
	closeOnce func() error
}

func (c *trackedUpgradeConn) Close() error { return c.closeOnce() }

func (c *trackedUpgradeConn) CloseWrite() error { return closeWrite(c.Conn) }

type trackedUpgradeBody struct {
	io.ReadWriteCloser
	closeOnce func() error
}

func (b *trackedUpgradeBody) Close() error { return b.closeOnce() }

func (b *trackedUpgradeBody) CloseWrite() error { return closeWrite(b.ReadWriteCloser) }

func closeWrite(conn io.Closer) error {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		return c.CloseWrite()
	}
	return http.ErrNotSupported
}

func (p *Proxy) routeInference(w http.ResponseWriter, r *http.Request, u *url.URL, d *decision) bool {
	d.receipt.inference = true
	d.receipt.tags = sessionReceiptTags(r.Header)
	if agent := r.Header.Get(AgentHeader); agent != "" && p.opts.Ticket == nil && !p.opts.DisableRouting {
		pick, ok, err := resolveAgentPick(p.Dir, r.Header.Get(SessionHeader), agent, r.Method == http.MethodPost, func() ([]byte, error) { return d.read(r) })
		if err != nil {
			p.opts.Logf("agent proxy: %s %s: %v", r.Method, u.Path, err)
			writeAPIError(w, "agent proxy: "+err.Error())
			return false
		}
		if ok {
			if err := p.route(r, d, agent, pick); err != nil {
				p.opts.Logf("agent proxy: %s %s: %v", r.Method, u.Path, err)
				writeAPIError(w, err.Error())
				return false
			}
		}
	}
	if d.pick.Word != "" {
		d.billedProfile = d.pick.Word
	} else {
		d.billedProfile = p.opts.Profile
	}
	return true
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
	replaceBody(out, d.body)
}

func (p *Proxy) rejectOverBudget(w http.ResponseWriter, r *http.Request, d *decision) bool {
	limit, spent, exceeded := p.gateBudget(d, d.billedProfile)
	if !exceeded {
		return false
	}
	if limit > 0 {
		p.opts.Logf("agent proxy: blocked %s %s on %s (monthly budget $%.2f / $%.2f)", r.Method, d.url.Path, d.billedProfile, spent, limit)
	}
	writeBudgetError(w, d.billedProfile, spent, limit)
	return true
}

func (p *Proxy) gateBudget(d *decision, profile string) (limit, spent float64, exceeded bool) {
	d.trackBudget = false
	if profile == "" || p.budget == nil {
		return 0, 0, false
	}
	limit, spent, exceeded, err := p.budget.Check(profile)
	if err != nil {
		p.opts.Logf("agent proxy: budget read for %s failed: %v", profile, err)
	}
	if !exceeded && limit > 0 {
		d.trackBudget = true
	}
	return limit, spent, exceeded
}

type idleTransport interface {
	http.RoundTripper
	CloseIdleConnections()
}

// failClosed is the transport's last word on the edge's decision: an inference
// request addressed to Anthropic itself goes only under the account word.
type failClosed struct{ *http.Transport }

func (f failClosed) RoundTrip(r *http.Request) (*http.Response, error) {
	if d, ok := r.Context().Value(ctxKey{}).(*decision); ok {
		if err := refuseFirstParty(r.URL, d); err != nil {
			return nil, err
		}
	}
	return f.Transport.RoundTrip(r)
}

func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// isOriginConnError reports a pre-response transport failure on a local origin
// hop: either a fresh TCP dial refused, or a pooled keep-alive socket torn down
// while the old daemon shut down (EPIPE, ECONNRESET, ECONNABORTED, EOF).
// Retries remain gated on OriginFunc returning a different host, so a live
// upstream never receives a duplicate request.
func isOriginConnError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isDialError(err) {
		return true
	}
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// dialRetryBody keeps an unread request body open when http.Transport closes
// it on a dial error (before any byte was sent), used when a body exceeds
// inferenceMax and is streamed instead of buffered.
type dialRetryBody struct {
	rc              io.ReadCloser
	mu              sync.Mutex
	armed           bool
	read            bool
	transportClosed bool
}

func (b *dialRetryBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	b.read = true
	b.mu.Unlock()
	return b.rc.Read(p)
}

func (b *dialRetryBody) Close() error {
	b.mu.Lock()
	b.transportClosed = true
	deferClose := b.armed && !b.read
	b.mu.Unlock()
	if deferClose {
		return nil
	}
	return b.rc.Close()
}

func (b *dialRetryBody) disarm() {
	b.mu.Lock()
	b.armed = false
	shouldClose := b.transportClosed && !b.read
	b.mu.Unlock()
	if shouldClose {
		_ = b.rc.Close()
	}
}

func (b *dialRetryBody) canReuse() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.read
}

// originRetry recovers from a gateway port move that happened in the window
// between OriginFunc(nil) and sending the request (either a refused TCP dial or
// a stale pooled keep-alive socket torn down by the restarting daemon): it
// refreshes the session origin once and retries only when the daemon moved to a
// new host.
type originRetry struct {
	idleTransport
	proxy *Proxy
}

func (o originRetry) RoundTrip(r *http.Request) (*http.Response, error) {
	d, _ := r.Context().Value(ctxKey{}).(*decision)
	if d == nil || d.lease != nil {
		return o.idleTransport.RoundTrip(r)
	}
	canSessionOrigin, canRoutedLoopback := o.refreshableOrigins(d)
	if !canSessionOrigin && !canRoutedLoopback {
		return o.idleTransport.RoundTrip(r)
	}
	attempt, drb, err := originRetryAttempt(r, d)
	if err != nil {
		return nil, err
	}
	if drb != nil {
		defer drb.disarm()
	}
	const maxRefreshes = 2
	var resp *http.Response
	for refresh := 0; ; refresh++ {
		resp, err = o.idleTransport.RoundTrip(attempt)
		if err == nil {
			return resp, nil
		}
		canRetry := false
		if drb != nil {
			canRetry = isDialError(err) && drb.canReuse()
		} else {
			canRetry = isOriginConnError(err)
		}
		if !canRetry || refresh >= maxRefreshes {
			return nil, err
		}
		retryReq := r.Clone(r.Context())
		var refreshed bool
		if canSessionOrigin {
			refreshed = o.refreshSessionOrigin(attempt, retryReq, d, drb)
		} else {
			refreshed = o.refreshRoutedOrigin(retryReq, d, drb)
		}
		if !refreshed {
			return nil, err
		}
		attempt = retryReq
	}
}

func (o originRetry) refreshableOrigins(d *decision) (bool, bool) {
	canSessionOrigin := d.target == nil && d.reqURL != nil && d.origin != nil && o.proxy.opts.OriginFunc != nil
	canRoutedLoopback := d.target != nil && d.target.Base != nil && netroute.Loopback(d.target.Base) && d.pick.Word != "" && o.proxy.opts.Resolve != nil
	return canSessionOrigin, canRoutedLoopback
}

func originRetryAttempt(r *http.Request, d *decision) (*http.Request, *dialRetryBody, error) {
	attempt := r.Clone(r.Context())
	var drb *dialRetryBody
	if d.body != nil {
		replaceBody(attempt, d.body)
	} else if r.Body != nil && r.Body != http.NoBody {
		wire, whole, rerr := readUpTo(attempt, inferenceMax)
		if rerr != nil {
			return nil, nil, rerr
		}
		if whole {
			d.body = wire
			replaceBody(attempt, d.body)
		} else {
			drb = &dialRetryBody{rc: attempt.Body, armed: true}
			attempt.Body = drb
		}
	}
	return attempt, drb, nil
}

func (o originRetry) refreshSessionOrigin(attempt, retryReq *http.Request, d *decision, drb *dialRetryBody) bool {
	staleHost := attempt.URL.Host
	fresh, rerr := o.proxy.opts.OriginFunc(d.origin)
	if rerr != nil || fresh == nil || fresh.Host == staleHost {
		if rerr != nil {
			o.proxy.opts.Logf("agent proxy: origin refresh after transport failure failed: %v", rerr)
		}
		return false
	}
	o.CloseIdleConnections()
	newURL := join(fresh, d.reqURL)
	d.origin, d.url = fresh, newURL
	retryReq.URL = newURL
	retryReq.Host = newURL.Host
	if d.body != nil {
		replaceBody(retryReq, d.body)
	} else if drb != nil {
		retryReq.Body = drb
	}
	o.proxy.opts.Logf("agent proxy: origin moved %s -> %s; retrying %s %s", staleHost, fresh.Host, retryReq.Method, newURL.Path)
	return true
}

func (o originRetry) refreshRoutedOrigin(retryReq *http.Request, d *decision, drb *dialRetryBody) bool {
	oldTarget := d.target
	staleHost := oldTarget.Base.Host
	relPath := strings.TrimPrefix(d.url.Path, originPath(oldTarget.Base))
	refreshPick := d.pick
	refreshPick.RefreshHost = staleHost
	freshTarget, rerr := o.proxy.opts.Resolve(refreshPick)
	if rerr != nil || freshTarget.Base == nil || freshTarget.Base.Host == "" || freshTarget.Base.Host == staleHost {
		if freshTarget.Release != nil {
			freshTarget.Release()
		}
		if rerr != nil {
			o.proxy.opts.Logf("agent proxy: target refresh for %s after transport failure failed: %v", d.pick.Word, rerr)
		}
		return false
	}
	o.CloseIdleConnections()
	if oldTarget.Release != nil {
		oldTarget.Release()
	}
	newURL := join(freshTarget.Base, &url.URL{Path: relPath, RawQuery: d.url.RawQuery})
	d.target = &freshTarget
	d.url = newURL
	applyDecision(retryReq, d)
	if d.body == nil && drb != nil {
		retryReq.Body = drb
	}
	o.proxy.opts.Logf("agent proxy: target %s moved %s -> %s; retrying %s %s", d.pick.Word, staleHost, freshTarget.Base.Host, retryReq.Method, newURL.Path)
	return true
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

func isFallbackStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusPaymentRequired
}

type bodyReadCloser struct {
	io.Reader
	io.Closer
}

const balancePeekMax = 64 << 10

// peekBalanceExhausted reports whether a fallback response signals profile-wide
// balance exhaustion (HTTP 402, or HTTP 429 carrying a balance-exhausted body),
// stamping X-Should-Retry: false and restoring resp.Body intact so callers
// without a fallback still receive the complete body without SDK retries.
func peekBalanceExhausted(resp *http.Response) bool {
	if shim.IsNonRetryableError(resp.StatusCode, nil) {
		resp.Header.Set(shim.ShouldRetryHeader, "false")
		return true
	}
	if resp.StatusCode != http.StatusTooManyRequests || resp.Body == nil {
		return false
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, balancePeekMax))
	resp.Body = bodyReadCloser{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	body := head
	if plain, _, err := decodeBody(head, resp.Header, balancePeekMax); err == nil {
		body = plain
	}
	if shim.IsNonRetryableError(resp.StatusCode, body) {
		resp.Header.Set(shim.ShouldRetryHeader, "false")
		return true
	}
	return false
}

// quotaFallback wraps failClosed for edge proxies: when a switched profile
// answers 429 (quota/balance exhausted) or 402 (payment required), it puts
// that profile (or model) on cooldown and walks the request's fallback chain
// (other held profiles, ending at the edge's base "route", never Anthropic
// first-party "account").
type quotaFallback struct {
	idleTransport
	proxy *Proxy
}

func (q quotaFallback) RoundTrip(r *http.Request) (resp *http.Response, err error) {
	d, _ := r.Context().Value(ctxKey{}).(*decision)
	if d != nil && d.edge != nil && d.edge.release != nil {
		es := d.edge
		defer func() { q.finishQuotaAttempt(es, resp, err) }()
	}
	resp, err = q.idleTransport.RoundTrip(r)
	if err != nil || resp == nil || !isFallbackStatus(resp.StatusCode) {
		return resp, err
	}
	if d == nil || d.edge == nil || !d.edge.inference {
		return resp, nil
	}
	return q.retryQuotaFallback(r, d, resp)
}

func (q quotaFallback) retryQuotaFallback(r *http.Request, d *decision, resp *http.Response) (*http.Response, error) {
	tried := map[string]bool{}
	for {
		failed := d.edge.via
		if !isSwitchedProfile(failed) {
			return resp, nil
		}
		tried[failed] = true
		now := q.proxy.opts.Edge.now()
		backoffModel := d.edge.served.model
		if peekBalanceExhausted(resp) {
			backoffModel = ""
		}
		q.proxy.opts.Edge.backoff.noteAndLog(failed, backoffModel, resp.Header.Get("Retry-After"), resp.StatusCode, now, q.proxy.opts.Edge.logf)
		if !d.edge.body.decoded {
			return resp, nil
		}
		retryReq, finalResp, prepErr := q.prepareQuotaFallback(r, d, resp, tried, failed, now)
		if retryReq == nil {
			return finalResp, prepErr
		}
		var err error
		resp, err = q.idleTransport.RoundTrip(retryReq)
		if err != nil || resp == nil || !isFallbackStatus(resp.StatusCode) {
			return resp, err
		}
	}
}

func (q quotaFallback) finishQuotaAttempt(es *edgeState, resp *http.Response, err error) {
	defer es.release()
	if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && es.served.model != "" {
		q.proxy.opts.Edge.pins.set(es.pinKey, es.served, q.proxy.opts.Edge.now())
	}
}

func (q quotaFallback) prepareQuotaFallback(r *http.Request, d *decision, resp *http.Response, tried map[string]bool, failed string, now time.Time) (*http.Request, *http.Response, error) {
	var lastBlocked *http.Response
	var retryReq *http.Request
	for {
		pin, ok := q.proxy.opts.Edge.nextFallback(d.edge, failed, " (quota fallback)", tried, now, false)
		if !ok {
			if lastBlocked != nil {
				drainResponse(resp)
				return nil, lastBlocked, nil
			}
			return nil, resp, nil
		}
		nextTarget := pin.target
		tried[nextTarget] = true
		billed := billingProfile(nextTarget, q.proxy.opts.Profile)
		if limit, spent, exceeded := q.proxy.gateBudget(d, billed); exceeded {
			if limit > 0 {
				q.proxy.opts.Logf("agent proxy: fallback blocked %s %s on %s (monthly budget $%.2f / $%.2f)", r.Method, d.edge.origin.Path, billed, spent, limit)
			}
			lastBlocked, _ = budgetErrorResponse(r, billed, spent, limit)
			continue
		}
		drainResponse(resp)
		var prepErr error
		retryReq, prepErr = q.proxy.opts.Edge.prepareFallback(r, d, pin, billed)
		if prepErr != nil {
			q.proxy.opts.Edge.logf("fallback  %s -> %s failed: %v", failed, nextTarget, prepErr)
			return nil, nil, prepErr
		}
		return retryReq, nil, nil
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
	if err := checkBoundBody(pick, obj, r.Method, strings.TrimPrefix(d.url.Path, originPath(d.origin))); err != nil {
		return fmt.Errorf("agent proxy: %w", err)
	}
	t, err := p.opts.Resolve(pick)
	if err != nil {
		if pick.Strict {
			return fmt.Errorf("agent proxy: explicit pick %s cannot be served: %w", pick.Word, err)
		}
		p.opts.Logf("agent proxy: %s cannot be served (%v); the agent stays on the session's route", pick.Word, err)
		return nil
	}
	out, err := rewriteBodyForPick(d.plain, obj, &pick, t, pick.Word == p.opts.Profile, p.Dir, agent)
	if err != nil {
		if t.Release != nil {
			t.Release()
		}
		return err
	}
	if !bytes.Equal(out, d.plain) {
		d.body = encodeBody(out, d.coding)
	}
	d.receipt.requestedModel = bodyModel(out)
	outURL := join(t.Base, &url.URL{Path: strings.TrimPrefix(d.url.Path, originPath(d.origin)), RawQuery: d.url.RawQuery})
	d.url, d.target, d.pick = outURL, &t, pick
	p.opts.Logf("agent proxy: route %s %s via %s", r.Method, outURL.Path, pick.Word)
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

func isInference(path string) bool {
	return path == "/v1/messages" || strings.HasPrefix(path, "/v1/messages/")
}

func proxyTransport(upstream *url.URL, tlsConfig *tls.Config) *http.Transport {
	tr := netroute.Transport(func(r *http.Request) (*url.URL, error) { return hopFor(upstream, r) })
	if tlsConfig != nil {
		tr.TLSClientConfig = tlsConfig.Clone()
	}
	tr.ForceAttemptHTTP2 = true
	return tr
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
	if !p.admit() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer p.active.Done()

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
		p.serveTLS(netroute.WithBufferedRead(conn, buf.Reader))
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(p.tunnels.shutdownCtx, cancel)
	up, err := dialTunnel(ctx, r.Host, p.opts.Upstream, p.opts.TLS)
	stop()
	cancel()
	if err != nil {
		var refusal *netroute.ConnectError
		if errors.As(err, &refusal) {
			p.opts.Logf("agent proxy: CONNECT refused by upstream: HTTP %d", refusal.StatusCode)
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	tunnel := rawTunnel{client: conn, upstream: up}
	if !p.tunnels.addRaw(tunnel) {
		_ = tunnel.Close()
		return
	}
	defer p.tunnels.removeRaw(tunnel)
	conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	tunnel.relay(buf.Reader)
}

type rawTunnel struct {
	client, upstream net.Conn
}

func (t rawTunnel) relay(clientReader io.Reader) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The reader also holds bytes the client sent right behind CONNECT.
		io.Copy(t.upstream, clientReader)
		_ = closeWrite(t.upstream)
	}()
	io.Copy(t.client, t.upstream)
	_ = t.Close()
	<-done
}

func (t rawTunnel) Close() error {
	return errors.Join(t.client.Close(), t.upstream.Close())
}

// serveTLS serves the HTTP requests a client sends inside one decrypted
// CONNECT to api.anthropic.com.
func (p *Proxy) serveTLS(raw net.Conn) {
	conn := tls.Server(raw, &tls.Config{GetCertificate: p.leafFor, NextProtos: []string{"http/1.1"}})
	srv := netroute.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := *r.URL
		u.Scheme, u.Host = firstParty.Scheme, firstParty.Host
		p.forward(w, r, &u, nil, nil)
	}), 5*time.Minute)
	ln := &oneConn{conn: conn, done: make(chan struct{})}
	if !p.tunnels.add(srv, ln) {
		_ = ln.Close()
		return
	}
	defer p.tunnels.remove(srv)
	defer ln.Close()
	raw.SetDeadline(time.Now().Add(30 * time.Second))
	if conn.Handshake() != nil {
		return
	}
	raw.SetDeadline(time.Time{})
	serveProxyHTTP(srv, ln, p.serveLog)
}

type tunnelTracker struct {
	rawConns
	closeOnce sync.Once
	serving   sync.WaitGroup
	servers   map[*http.Server]*oneConn
}

type rawConns struct {
	shutdownCtx    context.Context
	cancelShutdown context.CancelFunc
	mu             sync.Mutex
	closed         bool
	raw            map[io.Closer]struct{}
}

func newRawConns() rawConns {
	ctx, cancel := context.WithCancel(context.Background())
	return rawConns{shutdownCtx: ctx, cancelShutdown: cancel}
}

func (t *tunnelTracker) add(srv *http.Server, ln *oneConn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	if t.servers == nil {
		t.servers = make(map[*http.Server]*oneConn)
	}
	t.servers[srv] = ln
	t.serving.Add(1)
	return true
}

func (t *tunnelTracker) remove(srv *http.Server) {
	t.mu.Lock()
	delete(t.servers, srv)
	t.mu.Unlock()
	t.serving.Done()
}

func (t *rawConns) addRaw(conn io.Closer) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	if t.raw == nil {
		t.raw = make(map[io.Closer]struct{})
	}
	t.raw[conn] = struct{}{}
	return true
}

func (t *rawConns) removeRaw(conn io.Closer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.raw, conn)
}

func (t *rawConns) closeAll() {
	t.mu.Lock()
	t.closed = true
	if t.cancelShutdown != nil {
		t.cancelShutdown()
	}
	raw := t.raw
	t.raw = nil
	t.mu.Unlock()
	for conn := range raw {
		_ = conn.Close()
	}
}

func (t *tunnelTracker) stop() map[*http.Server]*oneConn {
	t.closeAll()
	t.mu.Lock()
	defer t.mu.Unlock()
	servers := t.servers
	t.servers = nil
	return servers
}

// oneConn hands out a single TLS connection. Closing the listener unblocks
// Accept without cutting off a connection already owned by http.Server.
type oneConn struct {
	conn     *tls.Conn
	done     chan struct{}
	mu       sync.Mutex
	accepted bool
}

func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	select {
	case <-l.done:
	default:
		if !l.accepted {
			l.accepted = true
			l.mu.Unlock()
			return &closeConn{Conn: l.conn, listener: l}, nil
		}
	}
	l.mu.Unlock()
	<-l.done
	return nil, http.ErrServerClosed
}

func (l *oneConn) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	select {
	case <-l.done:
		return nil
	default:
		close(l.done)
	}
	if !l.accepted {
		return l.conn.NetConn().Close()
	}
	return nil
}

func (l *oneConn) Addr() net.Addr { return l.conn.LocalAddr() }

type closeConn struct {
	net.Conn
	listener *oneConn
}

func (c *closeConn) Close() error {
	err := c.Conn.Close()
	_ = c.listener.Close()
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
	return netroute.DialConnect(ctx, via, addr, trust, 0)
}
