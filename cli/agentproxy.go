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
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// agentHop is one session's agent proxy (package agentproxy): started for one
// Claude Code run and stopped when it exits, so what it knows (the session's
// endpoint, the targets it resolved) never outlives that run. A subagent the
// router picked on another profile goes to that profile, as Claude Code's own
// subagent.
type heldBridge struct {
	b    *util.SharedBridge
	auth string
}

type resolvedHolds struct {
	lease   *daemonLease
	sb      *util.SharedBridge
	sbAuth  string
	gateway bool
}

type agentHop struct {
	p   *agentproxy.Proxy
	run string // its run dir: picks, the trust bundle, the Bash env file

	mu       sync.Mutex
	stopped  bool
	stopCh   chan struct{}
	targets  map[string]*target
	bridges  []heldBridge   // provider bridges this session holds a use of
	adapters []*daemonLease // daemon leases this session holds a use of
	logMu    sync.Mutex

	// originMu serializes session-origin lease refreshes across daemon restarts
	// and guards bashEnvBase/bashEnvTheirs so bash-env.sh stays in sync.
	originMu      sync.Mutex
	originRefresh func(*url.URL) (*url.URL, error)
	bashEnvBase   []string
	bashEnvTheirs string

	// idleAfter releases a subagent's daemon lease once no request has
	// used its target for this long (zero means idleSubagentHold). idleNow and
	// idleAfterFunc are test hooks for the clock and timer.
	idleAfter     time.Duration
	idleNow       func() time.Time
	idleAfterFunc func(time.Duration, func()) *time.Timer
}

type confStamp struct {
	mtime int64
	size  int64
}

// target is one profile's resolution, made once: requests for it wait on the
// first, and a failure is kept a while so a broken profile is not retried by
// every request of a busy agent.
type target struct {
	once      sync.Once
	t         agentproxy.Target
	err       error
	at        time.Time
	stamp     confStamp          // <profile>.conf mtime+size: edits evict the cached target
	sub       bool               // a subscription token, which its own sessions refresh in place
	gateway   bool               // a non-native gateway profile: validate per-pick AdapterModel
	lease     *daemonLease       // its daemon lease: a dead daemon evicts the cached target
	sb        *util.SharedBridge // its provider bridge: a dead one evicts the cached target
	sbAuth    string             // the provider bridge's auth dir, for Release on eviction
	inFlight  int                // active requests using this target; holds release once drained
	evicted   bool               // removed from h.targets; holds release once inFlight == 0
	released  bool               // holds already detached for Release
	lastUse   time.Time          // when the last request for this target finished
	idleTimer *time.Timer        // pending idle-release timer
	idleGen   uint64             // identifies the timer this target last armed
}

// idleSubagentHold is how long a subagent gateway target may go unused before
// its daemon lease is released. A later subagent request for the same
// profile resolves again and acquires the current route.
const idleSubagentHold = 10 * time.Minute

// adapterGone: the daemon/adapter a cached target names has exited, so the target is
// resolved again instead of failing every later request.
func adapterGone(lease *daemonLease) bool {
	return lease != nil && lease.Dead()
}

// bridgeGone: the provider bridge a cached target names has exited, so the
// target is resolved again instead of returning 502 on every later subagent turn.
func bridgeGone(sb *util.SharedBridge) bool {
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
func (l *launcher) hasMonthlyBudget(name string) bool {
	f, ok := l.readQuiet(name)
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
func (l *launcher) agentProxyEnv(name string, env []string) []string {
	l.swapAgents(nil).stop()
	metered := l.ticket.Metered()
	// A private adapter already meters at the provider connection. Only the
	// monthly gate, when configured, belongs in front of that adapter.
	nativeTicket := metered && l.guardedAdapterStop == nil
	fail := func(err error) []string {
		if metered {
			l.err("cannot start the required budget proxy: " + err.Error())
			return nil
		}
		l.log("agent proxy not started: " + err.Error())
		return env
	}
	daemonOrigin := l.hasDaemonSessionLease(name)
	if !nativeTicket && (inEdge() || (!daemonOrigin && (!router.Enabled() || metered) && !l.hasMonthlyBudget(name))) {
		return env
	}
	get := func(k string) string {
		if v, ok := envGet(env, k); ok {
			return v
		}
		return os.Getenv(k)
	}
	o := agentproxy.Options{Profile: name, ConfDir: l.dir, DisableRouting: metered || !router.Enabled()}
	base, _ := envGet(env, "ANTHROPIC_BASE_URL")
	b, native := nativeBase(base)
	if nativeTicket {
		o.Ticket = shim.NewLaunchAllowance(l.ticket)
	}
	if !native {
		u, err := url.Parse(b)
		if err != nil || u.Host == "" {
			return fail(errors.New("invalid proxy origin"))
		}
		o.Origin = u
	}
	o.Upstream = netroute.HTTPSProxy(get)
	extra := get("NODE_EXTRA_CA_CERTS")
	h, bundle, err := l.startAgentHop(o, extra)
	if err != nil {
		return fail(err)
	}
	restore, err := h.bashEnv(env, get("CLAUDE_ENV_FILE"))
	if err != nil {
		l.swapAgents(nil).stop()
		return fail(err)
	}
	h.startOriginWatch(l)
	addr := "http://127.0.0.1:" + strconv.Itoa(h.p.Port())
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
	return setEnv(env, agentproxy.DirEnv, h.p.Dir)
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
func (l *launcher) startAgentHop(o agentproxy.Options, extra string) (*agentHop, string, error) {
	ca, err := agentproxy.LoadCA(filepath.Join(l.dir, "agent-proxy"))
	if err != nil {
		return nil, "", err
	}
	h := &agentHop{
		run:     filepath.Join(l.dir, "run", "agent-proxy."+strconv.Itoa(l.launcherPID)),
		stopCh:  make(chan struct{}),
		targets: map[string]*target{},
	}
	if err := os.MkdirAll(h.run, 0o700); err != nil {
		return nil, "", err
	}
	// Registered before the proxy starts, so a TERM mid-start still removes the run dir.
	l.swapAgents(h)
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
		l.swapAgents(nil)
		os.RemoveAll(h.run)
		return nil, "", err
	}
	o.Dir = filepath.Join(h.run, "agents")
	o.Resolve = h.resolver(l)
	if o.Origin != nil && l.hasDaemonSessionLease(o.Profile) {
		o.OriginFunc = h.originRefresher(l, o.Profile, o.Origin)
		h.originRefresh = o.OriginFunc
	}
	o.Logf = func(format string, args ...any) {
		h.logMu.Lock()
		defer h.logMu.Unlock()
		l.log(fmt.Sprintf(format, args...))
	}
	p, err := agentproxy.Start(ca, o)
	if err != nil {
		l.swapAgents(nil)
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
	h.originMu.Lock()
	defer h.originMu.Unlock()
	h.bashEnvBase = slices.Clone(env)
	h.bashEnvTheirs = theirs
	return h.writeBashEnvLocked()
}

func (h *agentHop) writeBashEnvLocked() (string, error) {
	var b strings.Builder
	if h.bashEnvTheirs != "" {
		fmt.Fprintf(&b, "[ -r %s ] && . %s\n", shellQuote(h.bashEnvTheirs), shellQuote(h.bashEnvTheirs))
	}
	for _, k := range append(slices.Clone(sessionKeys), profile.ProxyExemptionEnv...) {
		if v, ok := envGet(h.bashEnvBase, k); ok {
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

func (l *launcher) hasDaemonSessionLease(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.guardedAdapterStop == nil && l.daemonLease != nil && l.daemonLease.daemon && l.adapterProfile == name
}

// originRefresher keeps a daemon-backed gateway session's origin URL pointing
// at the live daemon's current port across ccmorph-serve restarts and upgrades.
// On the fast path (lease alive and no stale dial), it returns the current URL
// with zero I/O; when the lease died or a dial was refused, concurrent callers
// coalesce under originMu to re-acquire one session lease and update bash-env.sh.
func (h *agentHop) originRefresher(l *launcher, name string, initial *url.URL) func(*url.URL) (*url.URL, error) {
	cur := initial
	return func(stale *url.URL) (*url.URL, error) {
		h.originMu.Lock()
		defer h.originMu.Unlock()
		if h.isStopped() {
			return nil, errors.New("agent proxy stopped")
		}
		l.mu.Lock()
		lease := l.daemonLease
		model := l.adapterModelHint
		pid := l.launcherPID
		l.mu.Unlock()
		if pid <= 0 {
			pid = os.Getpid()
		}
		if lease != nil && !lease.Dead() && (stale == nil || cur.Host != stale.Host) {
			return cur, nil
		}
		newLease, ok := acquireDaemonLease(daemonCore(l.libexec), l.dir, l.profileDirs, name, model, "session", pid, io.Discard)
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
		oldLease := l.daemonLease
		l.daemonLease, l.adapterPID, l.adapterPort = newLease, newLease.PID, newLease.Port
		l.mu.Unlock()
		oldLease.Close()
		cur = &next
		if len(h.bashEnvBase) > 0 {
			h.bashEnvBase = setEnv(h.bashEnvBase, "ANTHROPIC_BASE_URL", next.String())
			if _, err := h.writeBashEnvLocked(); err != nil {
				h.logMu.Lock()
				l.log("agent proxy: failed to update bash-env.sh: " + err.Error())
				h.logMu.Unlock()
			}
		}
		h.logMu.Lock()
		l.log("agent proxy: refreshed origin for " + name + " -> " + next.Host)
		h.logMu.Unlock()
		return cur, nil
	}
}

// startOriginWatch monitors the session's daemon lease EOF channel so a
// ccmorph-serve restart while the session is idle proactively re-acquires the
// lease and updates bash-env.sh immediately instead of waiting for the next turn.
func (h *agentHop) startOriginWatch(l *launcher) {
	if h.originRefresh == nil || h.stopCh == nil {
		return
	}
	refresh := h.originRefresh
	go func() {
		for {
			l.mu.Lock()
			lease := l.daemonLease
			l.mu.Unlock()
			if lease == nil || lease.lost == nil {
				return
			}
			select {
			case <-h.stopCh:
				return
			case <-lease.lost:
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
	if h.run != "" {
		os.RemoveAll(h.run)
	}
}

func (h *agentHop) detachHoldsLocked(e *target) (*daemonLease, heldBridge) {
	if e == nil || e.released {
		return nil, heldBridge{}
	}
	e.released = true
	var (
		dead       *daemonLease
		deadBridge heldBridge
	)
	if e.lease != nil {
		dead = e.lease
		h.adapters = slices.DeleteFunc(h.adapters, func(a *daemonLease) bool { return a == dead })
	}
	if e.sb != nil {
		deadBridge = heldBridge{b: e.sb, auth: e.sbAuth}
		h.bridges = slices.DeleteFunc(h.bridges, func(hb heldBridge) bool { return hb.b == deadBridge.b })
	}
	return dead, deadBridge
}

func releaseTargetHolds(dead *daemonLease, deadBridge heldBridge) {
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
	e.idleGen++
	if e.idleTimer != nil {
		e.idleTimer.Stop()
		e.idleTimer = nil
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
	gen := e.idleGen
	if h.idleAfterFunc != nil {
		e.idleTimer = h.idleAfterFunc(d, func() { h.releaseIdle(id, e, gen) })
	} else {
		e.idleTimer = time.AfterFunc(d, func() { h.releaseIdle(id, e, gen) })
	}
}

// releaseIdle runs when e's idle timer fires: it drops the cached target and
// its daemon lease only if the target is still idle and no request is in
// flight, releasing the lease outside h.mu.
func (h *agentHop) releaseIdle(id string, e *target, gen uint64) {
	h.mu.Lock()
	if h.targets[id] != e || e.idleGen != gen || e.lease == nil {
		h.mu.Unlock()
		return
	}
	if e.inFlight > 0 {
		h.mu.Unlock()
		return
	}
	if rem := h.idleHoldFor() - h.idleNowTime().Sub(e.lastUse); rem > 0 {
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

// resolver is where a pick's profile is served. Only the launcher's state is
// read, never a method that changes it: this runs on the proxy's goroutines.
func (h *agentHop) resolver(l *launcher) func(agentproxy.Pick) (agentproxy.Target, error) {
	dir, profiles, core, logPath := l.dir, l.profileDirs, daemonCore(l.libexec), l.logOrNull()
	resolve := func(pick agentproxy.Pick) (agentproxy.Target, resolvedHolds, error) {
		var holds resolvedHolds
		typ, env, err := util.ProfileEnv(dir, profiles, pick.Word, func(string) {})
		if err != nil {
			return agentproxy.Target{}, holds, err
		}
		if !agentProxyServes(typ) {
			return agentproxy.Target{}, holds, errNotServed
		}
		t := agentproxy.Target{Base: anthropicURL, Tiers: map[string]string{}}
		for _, tier := range modelid.TierWords {
			if v, ok := envGet(env, modelid.TierEnvKey(tier)); ok && v != "" {
				t.Tiers[tier] = v
			}
		}
		defaultModel, _ := envGet(env, "ANTHROPIC_MODEL")
		if defaultModel == "" {
			if f, err := profile.Read(dir, pick.Word, false, profile.Defaults(), func(string) {}); err == nil {
				defaultModel = f["model"]
			}
		}
		t.DefaultModel = modelid.TrimWindowMarker(defaultModel)
		switch typ {
		case "sub":
			tok, err := subToken(filepath.Join(profiles, pick.Word), quota.SubscriptionToken, l.claudeAuthCtx)
			if err != nil {
				return agentproxy.Target{}, holds, err
			}
			t.OAuth = tok
			return t, holds, nil
		case "provider":
			// The profile's bridge, joined or started as its own launch does,
			// and held for this session until it ends (or evicted if it dies).
			b, err := acquireBridge(dir, filepath.Dir(core), logPath, pick.Word, io.Discard)
			if err != nil {
				return agentproxy.Target{}, holds, err
			}
			auth := filepath.Join(dir, "auth", pick.Word)
			h.mu.Lock()
			h.bridges = append(h.bridges, heldBridge{b: b, auth: auth})
			h.mu.Unlock()
			holds.sb, holds.sbAuth = b, auth
			t.Base, t.Key = &url.URL{Scheme: "http", Host: "127.0.0.1:" + b.Port}, b.Key
			return t, holds, nil
		case "token":
			if t.OAuth, _ = envGet(env, "CLAUDE_CODE_OAUTH_TOKEN"); t.OAuth == "" {
				return agentproxy.Target{}, holds, errors.New("no OAuth token")
			}
			return t, holds, nil
		}
		t.Key, _ = envGet(env, "ANTHROPIC_API_KEY")
		base, _ := envGet(env, "ANTHROPIC_BASE_URL")
		b, native := nativeBase(base)
		if t.Base, err = url.Parse(b); err != nil || t.Base.Host == "" {
			return agentproxy.Target{}, holds, fmt.Errorf("profile %s has no usable base URL", pick.Word)
		}
		if native {
			return t, holds, nil
		}
		// The adapter is shared by every session and model on this profile, held
		// for this session until it ends. It is a subagent's route, not the
		// profile this session runs on, so its hold must never answer `ccmorph hop`
		// for the session (#1022). Resolve tier aliases and profile default model=
		// before acquiring so a cold-start adapter never probes a bare alias like
		// "opus"; per-pick Strict validation runs outside the per-profile cache.
		hint := agentproxy.Pick{Word: pick.Word, Model: pick.Model}
		adapterModel, _ := t.Spec().AdapterModel(hint)
		if modelid.IsTier(adapterModel) {
			hint.Model = ""
			adapterModel, _ = t.Spec().AdapterModel(hint)
			if modelid.IsTier(adapterModel) {
				adapterModel = ""
			}
		}
		lease, ok := acquireAdapterLease(core, dir, profiles, pick.Word, adapterModel, "subagent", l.launcherPID, io.Discard)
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
	return func(pick agentproxy.Pick) (agentproxy.Target, error) {
		// One daemon route serves every model on a profile (its shim prepares
		// newly requested models on demand), so a target is one profile.
		id := pick.Word
		confPath := filepath.Join(dir, pick.Word+".conf")
		st, statErr := os.Stat(confPath)
		var (
			dead       *daemonLease
			deadBridge heldBridge
		)
		evictLocked := func(e *target) {
			if e == nil {
				return
			}
			e.evicted = true
			e.cancelIdleLocked()
			if e.inFlight == 0 {
				dead, deadBridge = h.detachHoldsLocked(e)
			}
		}
		if statErr != nil {
			h.mu.Lock()
			if e := h.targets[id]; e != nil {
				evictLocked(e)
				delete(h.targets, id)
			}
			h.mu.Unlock()
			releaseTargetHolds(dead, deadBridge)
			if errors.Is(statErr, os.ErrNotExist) {
				return agentproxy.Target{}, fmt.Errorf("profile %q: %w", pick.Word, os.ErrNotExist)
			}
			return agentproxy.Target{}, statErr
		}
		stamp := confStamp{mtime: st.ModTime().UnixNano(), size: st.Size()}
		h.mu.Lock()
		e := h.targets[id]
		staleHost := pick.RefreshHost != "" && e != nil && e.t.Base != nil && e.t.Base.Host == pick.RefreshHost
		if e == nil || e.stamp != stamp || (e.err != nil && time.Since(e.at) > failureKept) || (e.sub && time.Since(e.at) > subTokenKept) || adapterGone(e.lease) || bridgeGone(e.sb) || staleHost {
			evictLocked(e)
			e = &target{stamp: stamp}
			h.targets[id] = e
		}
		e.inFlight++
		h.mu.Unlock()
		releaseTargetHolds(dead, deadBridge) // outside h.mu

		var releaseOnce sync.Once
		releaseUse := func() {
			releaseOnce.Do(func() {
				var (
					lease *daemonLease
					hb    heldBridge
				)
				h.mu.Lock()
				e.inFlight--
				e.lastUse = h.idleNowTime()
				if e.evicted && e.inFlight == 0 {
					lease, hb = h.detachHoldsLocked(e)
				} else if e.inFlight == 0 {
					h.armIdleLocked(id, e, h.idleHoldFor())
				}
				h.mu.Unlock()
				releaseTargetHolds(lease, hb)
			})
		}

		e.once.Do(func() {
			t, holds, err := resolve(pick)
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
