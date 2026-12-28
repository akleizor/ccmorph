package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

type heldBridge struct {
	b    *bridge.SharedBridge
	auth string
}

type resolvedHolds struct {
	lease   *daemonclient.DaemonLease
	sb      *bridge.SharedBridge
	sbAuth  string
	gateway bool
}

// agentHop is one session's agent proxy (package agentproxy): started for one
// Claude Code run and stopped when it exits, so what it knows (the session's
// endpoint, the targets it resolved) never outlives that run. A subagent the
// router picked on another profile goes to that profile, as Claude Code's own
// subagent.
type agentHop struct {
	p   *agentproxy.Proxy
	run string // its run dir: picks, the trust bundle, the Bash env file

	mu       sync.Mutex
	stopped  bool
	stopCh   chan struct{}
	watchWG  sync.WaitGroup
	targets  map[string]*target
	bridges  []heldBridge                // provider bridges this session holds a use of
	adapters []*daemonclient.DaemonLease // daemon leases this session holds a use of
	logMu    sync.Mutex

	origin agentOrigin

	// idleAfter releases a subagent's daemon lease once no request has
	// used its target for this long (zero means idleSubagentHold). idleNow and
	// idleAfterFunc are test hooks for the clock and timer.
	idleAfter     time.Duration
	idleNow       func() time.Time
	idleAfterFunc func(time.Duration, func()) *time.Timer
}

// agentOrigin serializes session-origin lease refreshes across daemon restarts
// and keeps the shared bash-env.sh in sync.
type agentOrigin struct {
	mu            sync.Mutex
	refresh       func(*url.URL) (*url.URL, error)
	bashEnvBase   []string
	bashEnvTheirs string
}

type confStamp struct {
	mtime int64
	size  int64
}

type cachedConfMeta struct {
	stamp        confStamp
	typ          string
	env          []string
	tiers        map[string]string
	defaultModel string
}

// target is one profile's resolution, made once: requests for it wait on the
// first, and a failure is kept a while so a broken profile is not retried by
// every request of a busy agent.
type target struct {
	once     sync.Once
	t        agentproxy.Target
	err      error
	at       time.Time
	stamp    confStamp                 // <profile>.conf mtime+size: edits evict the cached target
	sub      bool                      // a subscription token, which its own sessions refresh in place
	gateway  bool                      // a non-native gateway profile: validate per-pick AdapterModel
	lease    *daemonclient.DaemonLease // its daemon lease: a dead daemon evicts the cached target
	sb       *bridge.SharedBridge      // its provider bridge: a dead one evicts the cached target
	sbAuth   string                    // the provider bridge's auth dir, for Release on eviction
	inFlight int                       // active requests using this target; holds release once drained
	evicted  bool                      // removed from h.targets; holds release once inFlight == 0
	released bool                      // holds already detached for Release
	idle     targetIdle
}

type targetIdle struct {
	lastUse    time.Time   // when the last request for this target finished
	timer      *time.Timer // pending idle-release timer
	generation uint64      // identifies the timer this target last armed
}

// idleSubagentHold is how long a subagent gateway target may go unused before
// its daemon lease is released. A later subagent request for the same
// profile resolves again and acquires the current route.
const idleSubagentHold = 10 * time.Minute

// adapterGone: the daemon/adapter a cached target names has exited, so the target is
// resolved again instead of failing every later request.
func adapterGone(lease *daemonclient.DaemonLease) bool {
	return lease != nil && lease.Dead()
}

// bridgeGone: the provider bridge a cached target names has exited, so the
// target is resolved again instead of returning 502 on every later subagent turn.
func bridgeGone(sb *bridge.SharedBridge) bool {
	if sb == nil {
		return false
	}
	pid, err := strconv.Atoi(sb.PID)
	return err == nil && pid > 0 && proc.Probe(pid) == proc.Gone
}

const failureKept = time.Minute

// subTokenKept is how long a subscription token read stands: the account's
// own Claude Code sessions refresh the access token in the keychain, so a
// long agent run reads it again rather than send an expired one.
const subTokenKept = 5 * time.Minute

var anthropicURL = &url.URL{Scheme: "https", Host: "api.anthropic.com"}

// sessionKeys are what the proxy changes in the session's env. Claude Code's
// Bash children get them back as they were (CLAUDE_ENV_FILE), so curl or
// Python in a session never meets the proxy or its CA.
var sessionKeys = []string{"HTTPS_PROXY", "https_proxy", "NODE_EXTRA_CA_CERTS", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_TETHER_LIVE", agentproxy.DirEnv}

// hasMonthlyBudget reports whether profile declares a positive monthly_budget_usd.
func hasMonthlyBudget(flow *runtimeEnv, name string) bool {
	f, ok := flow.readQuiet(name)
	if !ok {
		return false
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(f["monthly_budget_usd"]), 64)
	return err == nil && v > 0
}

// agentProxyEnv starts this run's agent proxy when the router is on or the
// profile declares a monthly_budget_usd cap, and puts the session behind it. A
// session on Anthropic's own endpoint keeps it as its base URL and reaches it
// through the proxy as an HTTPS proxy; a session on any other endpoint gets the
// proxy as its base URL, which sends it on to that endpoint. Inside a Remote
// Control edge the edge's own proxy routes agents and enforces budgets instead.
// The run before it, if any, has already ended: its proxy is stopped here.
func (flow *sessionState) agentProxyEnv(name string, env []string) []string {
	flow.swapAgents(nil).stop()
	metered := flow.adapter.ticket.Metered()
	// A private adapter already meters at the provider connection. Only the
	// monthly gate, when configured, belongs in front of that adapter.
	nativeTicket := metered && flow.adapter.guardedStop == nil
	fail := func(err error) []string {
		if metered {
			flow.env.err("cannot start the required budget proxy: " + err.Error())
			return nil
		}
		flow.env.log("agent proxy not started: " + err.Error())
		return env
	}
	if !agentProxyNeeded(flow, name, nativeTicket, metered) {
		return env
	}
	get := func(k string) string {
		if v, ok := envGet(env, k); ok {
			return v
		}
		return os.Getenv(k)
	}
	o := agentproxy.Options{Profile: name, ConfDir: flow.env.dir, DisableRouting: metered || !router.Enabled()}
	if nativeTicket {
		o.Ticket = shim.NewLaunchAllowance(flow.adapter.ticket)
	}
	origin, native, err := agentProxyOrigin(env)
	if err != nil {
		return fail(err)
	}
	o.Origin = origin
	o.Upstream = netroute.HTTPSProxy(get)
	extra := get("NODE_EXTRA_CA_CERTS")
	h, bundle, err := flow.startAgentHop(o, extra)
	if err != nil {
		return fail(err)
	}
	restore, err := h.bashEnv(env, get("CLAUDE_ENV_FILE"))
	if err != nil {
		flow.swapAgents(nil).stop()
		return fail(err)
	}
	h.startOriginWatch(flow)
	addr := "http://127.0.0.1:" + strconv.Itoa(h.p.Port())
	return applyAgentProxyEnv(env, native, nativeTicket, addr, bundle, restore, h.p.Dir)
}

func agentProxyNeeded(flow *sessionState, name string, nativeTicket, metered bool) bool {
	daemonOrigin := flow.hasDaemonSessionLease(name, true)
	if nativeTicket {
		return true
	}
	if inEdge() {
		return false
	}
	if daemonOrigin {
		return true
	}
	if router.Enabled() && !metered {
		return true
	}
	return hasMonthlyBudget(flow.env, name)
}

func agentProxyOrigin(env []string) (*url.URL, bool, error) {
	base, _ := envGet(env, "ANTHROPIC_BASE_URL")
	b, native := nativeBase(base)
	if native {
		return nil, true, nil
	}
	u, err := url.Parse(b)
	if err != nil || u.Host == "" {
		return nil, false, errors.New("invalid proxy origin")
	}
	return u, false, nil
}

func applyAgentProxyEnv(env []string, native, nativeTicket bool, addr, bundle, restore, dir string) []string {
	if native {
		if nativeTicket {
			// Ambient proxy exemptions must not route inference around the guard.
			for _, key := range profile.ProxyExemptionEnv {
				env = setEnv(env, key, "localhost,127.0.0.1,::1")
			}
		}
		env = setEnv(env, "HTTPS_PROXY", addr)
		env = setEnv(env, "https_proxy", addr)
		env = setEnv(env, "NODE_EXTRA_CA_CERTS", bundle)
	} else {
		env = setEnv(env, "ANTHROPIC_BASE_URL", addr)
	}
	// The proxy cannot serve a tether `thread: continue` request on a routed agent,
	// so the session turns it off as the edge path does (edgeEnv).
	env = setEnv(env, "CLAUDE_CODE_TETHER_LIVE", "0")
	env = setEnv(env, "CLAUDE_ENV_FILE", restore)
	return setEnv(env, agentproxy.DirEnv, dir)
}

func setEnv(env []string, key, val string) []string {
	out := env[:0:0]
	for _, e := range env {
		if !strings.HasPrefix(e, key+"=") {
			out = append(out, e)
		}
	}
	return append(out, key+"="+val)
}

// startAgentHop starts the proxy with o and writes the trust bundle the
// session gets: ccmorph's CA and the one the session already trusted.
func (flow *sessionState) startAgentHop(o agentproxy.Options, extra string) (*agentHop, string, error) {
	ca, err := agentproxy.LoadCA(filepath.Join(flow.env.dir, "agent-proxy"))
	if err != nil {
		return nil, "", err
	}
	h := &agentHop{
		run:     filepath.Join(flow.env.dir, "run", "agent-proxy."+strconv.Itoa(flow.env.launcherPID)),
		stopCh:  make(chan struct{}),
		targets: map[string]*target{},
	}
	if err := os.MkdirAll(h.run, 0o700); err != nil {
		return nil, "", err
	}
	// Registered before the proxy starts, so a TERM mid-start still removes the run dir.
	flow.swapAgents(h)
	bundle := append([]byte{}, ca.PEM...)
	if extra != "" {
		if b, err := os.ReadFile(extra); err == nil {
			bundle = append(append(bundle, '\n'), b...)
			if pool, err := x509.SystemCertPool(); err == nil && pool.AppendCertsFromPEM(b) {
				o.TLS = &tls.Config{RootCAs: pool}
			}
		}
	}
	bundlePath := filepath.Join(h.run, "ca-bundle.pem")
	if err := os.WriteFile(bundlePath, bundle, 0o600); err != nil {
		flow.swapAgents(nil)
		os.RemoveAll(h.run)
		return nil, "", err
	}
	o.Dir = filepath.Join(h.run, "agents")
	o.Resolve = h.resolver(flow.env)
	if o.Origin != nil && flow.hasDaemonSessionLease(o.Profile, false) {
		o.OriginFunc = h.originRefresher(flow, o.Profile, o.Origin)
		h.origin.refresh = o.OriginFunc
	}
	o.Logf = func(format string, args ...any) {
		h.logMu.Lock()
		defer h.logMu.Unlock()
		flow.env.log(fmt.Sprintf(format, args...))
	}
	p, err := agentproxy.Start(ca, o)
	if err != nil {
		flow.swapAgents(nil)
		os.RemoveAll(h.run)
		return nil, "", err
	}
	h.mu.Lock()
	h.p = p
	h.mu.Unlock()
	o.Logf("agent proxy listening on 127.0.0.1:%d", h.p.Port())
	return h, bundlePath, nil
}

// bashEnv writes the file Claude Code sources before each Bash command: the
// session's own value of every key the proxy changed, after the person's own
// CLAUDE_ENV_FILE, if any.
func (h *agentHop) bashEnv(env []string, theirs string) (string, error) {
	h.origin.mu.Lock()
	defer h.origin.mu.Unlock()
	h.origin.bashEnvBase = slices.Clone(env)
	h.origin.bashEnvTheirs = theirs
	return h.writeBashEnvLocked()
}

func (h *agentHop) writeBashEnvLocked() (string, error) {
	var b strings.Builder
	if h.origin.bashEnvTheirs != "" {
		fmt.Fprintf(&b, "[ -r %s ] && . %s\n", shellQuote(h.origin.bashEnvTheirs), shellQuote(h.origin.bashEnvTheirs))
	}
	for _, k := range append(slices.Clone(sessionKeys), profile.ProxyExemptionEnv...) {
		if v, ok := envGet(h.origin.bashEnvBase, k); ok {
			fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(v))
		} else if v, ok := os.LookupEnv(k); ok && k != agentproxy.DirEnv && !slices.Contains(profile.BackendEnv, k) {
			// A backend key absent from the launch env is one `util claude-session`
			// cleared before exec: the session never had the launcher's value.
			fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(v))
		} else {
			fmt.Fprintf(&b, "unset %s\n", k)
		}
	}
	path := filepath.Join(h.run, "bash-env.sh")
	return path, paths.AtomicWrite(paths.WriteIn{
		Path: path,
		Temp: ".bash-env-",
		Data: []byte(b.String()),
		Mode: 0o600,
	})
}

func (h *agentHop) isStopped() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.stopped
}

func (flow *sessionState) hasDaemonSessionLease(name string, supervisedOnly bool) bool {
	flow.mu.Lock()
	defer flow.mu.Unlock()
	if flow.adapter.guardedStop != nil || flow.adapter.lease == nil || !flow.adapter.lease.Daemon || flow.adapter.profile != name {
		return false
	}
	return !supervisedOnly || flow.adapter.lease.Supervised
}

// originRefresher keeps a daemon-backed gateway session's origin URL pointing
// at the live daemon's current port across ccmorph-serve restarts and upgrades.
// On the fast path (lease alive and no stale dial), it returns the current URL
// with zero I/O; when the lease died or a dial was refused, concurrent callers
// coalesce under originMu to re-acquire one session lease and update bash-env.sh.
func (h *agentHop) originRefresher(l *sessionState, name string, initial *url.URL) func(*url.URL) (*url.URL, error) {
	cur := initial
	return func(stale *url.URL) (*url.URL, error) {
		h.origin.mu.Lock()
		defer h.origin.mu.Unlock()
		if h.isStopped() {
			return nil, errors.New("agent proxy stopped")
		}
		l.mu.Lock()
		lease := l.adapter.lease
		model := l.adapter.modelHint
		pid := l.env.launcherPID
		l.mu.Unlock()
		if pid <= 0 {
			pid = os.Getpid()
		}
		if lease != nil && !lease.Dead() && (stale == nil || cur.Host != stale.Host) {
			return cur, nil
		}
		newLease, ok := daemonclient.AcquireDaemonLease(daemonCore(l.env.libexec), l.env.dir, l.env.profileDirs, name, model, "session", pid, io.Discard)
		if !ok || newLease.Port == "" {
			newLease.Close()
			return nil, fmt.Errorf("adapter for %s did not restart", name)
		}
		if h.isStopped() {
			newLease.Close()
			return nil, errors.New("agent proxy stopped")
		}
		next := *cur
		next.Scheme = "http"
		next.Host = "127.0.0.1:" + newLease.Port
		l.mu.Lock()
		oldLease := l.adapter.lease
		l.adapter.lease, l.adapter.pid, l.adapter.port = newLease, newLease.PID, newLease.Port
		l.mu.Unlock()
		oldLease.Close()
		cur = &next
		if len(h.origin.bashEnvBase) > 0 {
			h.origin.bashEnvBase = setEnv(h.origin.bashEnvBase, "ANTHROPIC_BASE_URL", next.String())
			if _, err := h.writeBashEnvLocked(); err != nil {
				h.logMu.Lock()
				l.env.log("agent proxy: failed to update bash-env.sh: " + err.Error())
				h.logMu.Unlock()
			}
		}
		h.logMu.Lock()
		l.env.log("agent proxy: refreshed origin for " + name + " -> " + next.Host)
		h.logMu.Unlock()
		return cur, nil
	}
}

// startOriginWatch monitors the session's daemon lease EOF channel so a
// ccmorph-serve restart while the session is idle proactively re-acquires the
// lease and updates bash-env.sh immediately instead of waiting for the next turn.
func (h *agentHop) startOriginWatch(l *sessionState) {
	if h.origin.refresh == nil || h.stopCh == nil {
		return
	}
	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return
	}
	h.watchWG.Add(1)
	h.mu.Unlock()
	refresh := h.origin.refresh
	go func() {
		defer h.watchWG.Done()
		for {
			l.mu.Lock()
			lease := l.adapter.lease
			l.mu.Unlock()
			if lease == nil || lease.Lost() == nil {
				return
			}
			select {
			case <-h.stopCh:
				return
			case <-lease.Lost():
			}
			if h.isStopped() {
				return
			}
			backoff := 100 * time.Millisecond
			for !h.isStopped() {
				if _, err := refresh(nil); err == nil {
					break
				}
				select {
				case <-h.stopCh:
					return
				case <-time.After(backoff):
					if backoff < 2*time.Second {
						backoff *= 2
					}
				}
			}
		}
	}()
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// stop ends the proxy and removes its run dir, and lets go of the provider
// bridges and gateway adapters it joined: the last user out stops one.
func (h *agentHop) stop() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if !h.stopped {
		h.stopped = true
		if h.stopCh != nil {
			close(h.stopCh)
		}
	}
	p := h.p
	for _, e := range h.targets {
		e.evicted = true
		e.released = true
		e.cancelIdleLocked()
	}
	bridges := h.bridges
	adapters := h.adapters
	h.bridges, h.adapters = nil, nil
	h.mu.Unlock()
	if p != nil {
		p.Close()
	}
	for _, a := range adapters {
		a.Close()
	}
	for _, b := range bridges {
		b.b.Release(b.auth)
	}
	h.watchWG.Wait()
	if h.run != "" {
		os.RemoveAll(h.run)
	}
}

func (h *agentHop) detachHoldsLocked(e *target) (*daemonclient.DaemonLease, heldBridge) {
	if e == nil || e.released {
		return nil, heldBridge{}
	}
	e.released = true
	var (
		dead       *daemonclient.DaemonLease
		deadBridge heldBridge
	)
	if e.lease != nil {
		dead = e.lease
		h.adapters = slices.DeleteFunc(h.adapters, func(a *daemonclient.DaemonLease) bool { return a == dead })
	}
	if e.sb != nil {
		deadBridge = heldBridge{b: e.sb, auth: e.sbAuth}
		h.bridges = slices.DeleteFunc(h.bridges, func(hb heldBridge) bool { return hb.b == deadBridge.b })
	}
	return dead, deadBridge
}

func releaseTargetHolds(dead *daemonclient.DaemonLease, deadBridge heldBridge) {
	dead.Close()
	if deadBridge.b != nil {
		deadBridge.b.Release(deadBridge.auth)
	}
}

func (h *agentHop) idleHoldFor() time.Duration {
	if h.idleAfter > 0 {
		return h.idleAfter
	}
	return idleSubagentHold
}

func (h *agentHop) idleNowTime() time.Time {
	if h.idleNow != nil {
		return h.idleNow()
	}
	return time.Now()
}

// cancelIdleLocked ends e's pending idle hold in one step: idleGen++ reads an
// already-fired callback stale, and the timer is stopped and forgotten. Every
// path that ends a hold — stop, rearm, idle release, eviction — goes through
// here, so the invalidation and the stop cannot drift apart: a target whose
// timer outlived its invalidation releases a hold a live request has taken
// back. Callers hold h.mu (#1627).
func (e *target) cancelIdleLocked() {
	e.idle.generation++
	if e.idle.timer != nil {
		e.idle.timer.Stop()
		e.idle.timer = nil
	}
}

// armIdleLocked schedules releasing e's SharedAdapter hold once d passes with
// no new use. A previous timer is stopped, and idleGen makes an already-fired
// callback stale.
func (h *agentHop) armIdleLocked(id string, e *target, d time.Duration) {
	if e.lease == nil || e.evicted || e.released || e.inFlight > 0 || h.targets[id] != e {
		return
	}
	e.cancelIdleLocked()
	gen := e.idle.generation
	if h.idleAfterFunc != nil {
		e.idle.timer = h.idleAfterFunc(d, func() { h.releaseIdle(id, e, gen) })
	} else {
		e.idle.timer = time.AfterFunc(d, func() { h.releaseIdle(id, e, gen) })
	}
}

// releaseIdle runs when e's idle timer fires: it drops the cached target and
// its daemon lease only if the target is still idle and no request is in
// flight, releasing the lease outside h.mu.
func (h *agentHop) releaseIdle(id string, e *target, gen uint64) {
	h.mu.Lock()
	if h.targets[id] != e || e.idle.generation != gen || e.lease == nil {
		h.mu.Unlock()
		return
	}
	if e.inFlight > 0 {
		h.mu.Unlock()
		return
	}
	if rem := h.idleHoldFor() - h.idleNowTime().Sub(e.idle.lastUse); rem > 0 {
		h.armIdleLocked(id, e, rem)
		h.mu.Unlock()
		return
	}
	delete(h.targets, id)
	e.evicted = true
	e.cancelIdleLocked()
	sa, hb := h.detachHoldsLocked(e)
	h.mu.Unlock()
	releaseTargetHolds(sa, hb)
}

// errNotServed: a profile whose sign-in the proxy cannot carry yet.
var errNotServed = errors.New("not served by the agent proxy")

// agentProxyServes is whether the agent proxy can serve a profile of this type:
// one the hook may leave a pick for. It reads only the launcher's own copy of
// the profile, never the session's env.
func agentProxyServes(typ string) bool {
	return typ == "token" || typ == "apikey" || typ == "proxy" || typ == "provider" || typ == "sub"
}

type hopResolveEnv struct {
	dir         string
	profiles    string
	core        string
	logPath     string
	launcherPID int
	authCmd     func(context.Context, string, ...string) *exec.Cmd
}

func (h *agentHop) resolvePickOnce(env hopResolveEnv, pick agentproxy.Pick) (agentproxy.Target, resolvedHolds, error) {
	var holds resolvedHolds
	meta, err := loadProfileTargetMeta(env.dir, env.profiles, pick.Word, confStamp{})
	if err != nil {
		return agentproxy.Target{}, holds, err
	}
	t, err := targetFromMeta(meta)
	if err != nil {
		return agentproxy.Target{}, holds, err
	}
	if meta.typ != "apikey" && meta.typ != "proxy" {
		res, sb, sbAuth, err := resolveNonGatewayTarget(meta.typ, meta.env, t, env.dir, env.profiles, env.core, env.logPath, pick.Word, env.authCmd)
		if err != nil {
			return agentproxy.Target{}, holds, err
		}
		if sb != nil {
			h.mu.Lock()
			h.bridges = append(h.bridges, heldBridge{b: sb, auth: sbAuth})
			h.mu.Unlock()
			holds.sb, holds.sbAuth = sb, sbAuth
		}
		return res, holds, nil
	}
	t, native, err := prepareGatewayTarget(meta.env, t, pick.Word)
	if err != nil || native {
		return t, holds, err
	}
	lease, ok := daemonclient.AcquireDaemonLease(env.core, env.dir, env.profiles, pick.Word, adapterModelHint(t, pick), "subagent", env.launcherPID, io.Discard)
	if !ok {
		return agentproxy.Target{}, holds, fmt.Errorf("adapter for %s did not start", pick.Word)
	}
	port := lease.Port
	if lease.Native {
		port = ""
	} else if port == "" {
		lease.Close()
		return agentproxy.Target{}, holds, fmt.Errorf("adapter for %s named no port", pick.Word)
	} else {
		h.mu.Lock()
		h.adapters = append(h.adapters, lease)
		h.mu.Unlock()
		holds.lease = lease
	}
	if port != "" { // else the endpoint serves this model as it is
		t.Base = &url.URL{Scheme: "http", Host: "127.0.0.1:" + port}
	}
	holds.gateway = true
	return t, holds, nil
}

func (h *agentHop) evictTargetLocked(e *target) (*daemonclient.DaemonLease, heldBridge) {
	if e == nil {
		return nil, heldBridge{}
	}
	e.evicted = true
	e.cancelIdleLocked()
	if e.inFlight == 0 {
		return h.detachHoldsLocked(e)
	}
	return nil, heldBridge{}
}

func (h *agentHop) evictMissingTarget(id string) {
	var (
		dead       *daemonclient.DaemonLease
		deadBridge heldBridge
	)
	h.mu.Lock()
	if e := h.targets[id]; e != nil {
		dead, deadBridge = h.evictTargetLocked(e)
		delete(h.targets, id)
	}
	h.mu.Unlock()
	releaseTargetHolds(dead, deadBridge)
}

func targetNeedsRefresh(e *target, stamp confStamp, refreshHost string) bool {
	if e == nil || e.stamp != stamp {
		return true
	}
	if e.err != nil && time.Since(e.at) > failureKept {
		return true
	}
	if e.sub && time.Since(e.at) > subTokenKept {
		return true
	}
	if adapterGone(e.lease) || bridgeGone(e.sb) {
		return true
	}
	return refreshHost != "" && e.t.Base != nil && e.t.Base.Host == refreshHost
}

func (h *agentHop) checkoutTarget(id string, stamp confStamp, refreshHost string) *target {
	var (
		dead       *daemonclient.DaemonLease
		deadBridge heldBridge
	)
	h.mu.Lock()
	e := h.targets[id]
	if targetNeedsRefresh(e, stamp, refreshHost) {
		dead, deadBridge = h.evictTargetLocked(e)
		e = &target{stamp: stamp}
		h.targets[id] = e
	}
	e.inFlight++
	h.mu.Unlock()
	releaseTargetHolds(dead, deadBridge) // outside h.mu
	return e
}

func (h *agentHop) makeReleaseUse(id string, e *target) func() {
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			var (
				lease *daemonclient.DaemonLease
				hb    heldBridge
			)
			h.mu.Lock()
			e.inFlight--
			e.idle.lastUse = h.idleNowTime()
			if e.evicted && e.inFlight == 0 {
				lease, hb = h.detachHoldsLocked(e)
			} else if e.inFlight == 0 {
				h.armIdleLocked(id, e, h.idleHoldFor())
			}
			h.mu.Unlock()
			releaseTargetHolds(lease, hb)
		})
	}
}

// resolver is where a pick's profile is served. Only the launcher's state is
// read, never a method that changes it: this runs on the proxy's goroutines.
func (h *agentHop) resolver(l *runtimeEnv) func(agentproxy.Pick) (agentproxy.Target, error) {
	env := hopResolveEnv{
		dir:         l.dir,
		profiles:    l.profileDirs,
		core:        daemonCore(l.libexec),
		logPath:     logOrNull(l),
		launcherPID: l.launcherPID,
		authCmd:     (&addWizard{env: l}).claudeAuthCtx,
	}
	return func(pick agentproxy.Pick) (agentproxy.Target, error) {
		// One daemon route serves every model on a profile (its shim prepares
		// newly requested models on demand), so a target is one profile.
		id := pick.Word
		st, statErr := os.Stat(filepath.Join(env.dir, pick.Word+".conf"))
		if statErr != nil {
			h.evictMissingTarget(id)
			if errors.Is(statErr, os.ErrNotExist) {
				return agentproxy.Target{}, fmt.Errorf("profile %q: %w", pick.Word, os.ErrNotExist)
			}
			return agentproxy.Target{}, statErr
		}
		stamp := confStamp{mtime: st.ModTime().UnixNano(), size: st.Size()}
		e := h.checkoutTarget(id, stamp, pick.RefreshHost)
		releaseUse := h.makeReleaseUse(id, e)

		e.once.Do(func() {
			t, holds, err := h.resolvePickOnce(env, pick)
			h.mu.Lock()
			e.t, e.err, e.at, e.sub, e.gateway, e.lease, e.sb, e.sbAuth = t, err, time.Now(), t.OAuth != "", holds.gateway, holds.lease, holds.sb, holds.sbAuth
			h.mu.Unlock()
		})
		h.mu.Lock()
		t, err, gateway := e.t, e.err, e.gateway
		h.mu.Unlock()
		if err != nil {
			releaseUse()
			return agentproxy.Target{}, err
		}
		if gateway {
			if _, err := t.Spec().AdapterModel(pick); err != nil {
				releaseUse()
				return agentproxy.Target{}, err
			}
		}
		t.Release = releaseUse
		return t, nil
	}
}

// subToken is the access token of a Claude account's sign-in, as its own launch
// would find it: read from the keychain item Claude Code keeps for the config
// dir. An expired one is refreshed by Claude Code itself (`claude auth status`
// renews the sign-in as any launch does, under its own lock), never by a token
// call of ccmorph's: a second refresh would spend the single-use refresh token
// under the sessions that hold it.
func subToken(dir string, read func(string) (string, string, error), auth func(context.Context, string, ...string) *exec.Cmd) (string, error) {
	tok, _, err := read(dir)
	if err == nil || !strings.Contains(err.Error(), "expired") {
		return tok, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := auth(ctx, dir, "status")
	cmd.WaitDelay = time.Second
	cmd.Run()
	tok, _, err = read(dir)
	return tok, err
}
