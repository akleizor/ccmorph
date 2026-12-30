package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/netroute"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// agentHop is one session's agent proxy (package agentproxy): started for one
// Claude Code run and stopped when it exits, so what it knows (the session's
// endpoint, the targets it resolved) never outlives that run. A subagent the
// router picked on another profile goes to that profile, as Claude Code's own
// subagent.
type agentHop struct {
	p   *agentproxy.Proxy
	run string // its run dir: picks, the trust bundle, the Bash env file

	mu      sync.Mutex
	stopped bool
	stopCh  chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	watchWG sync.WaitGroup
	targets *gatewayd.TargetCache
	logMu   sync.Mutex

	origin agentOrigin
}

// agentOrigin serializes session-origin lease refreshes across daemon restarts
// and keeps the shared bash-env.sh in sync.
type agentOrigin struct {
	mu            sync.Mutex
	refresh       func(*url.URL) (*url.URL, error)
	bashEnvBase   []string
	bashEnvTheirs string
}

// idleSubagentHold is how long a subagent gateway target may go unused before
// its daemon lease is released. A later subagent request for the same
// profile resolves again and acquires the current route.
const idleSubagentHold = 10 * time.Minute

// sessionKeys are what the proxy changes in the session's env. Claude Code's
// Bash children get them back as they were (CLAUDE_ENV_FILE), so curl or
// Python in a session never meets the proxy or its CA.
var sessionKeys = []string{"HTTPS_PROXY", "https_proxy", "NODE_EXTRA_CA_CERTS", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_TETHER_LIVE", agentproxy.DirEnv}

// hasMonthlyBudget reports whether profile declares a positive monthly_budget_usd.
func (flow *proxySession) hasMonthlyBudget(name string) bool {
	f, ok := flow.env.profiles.readQuiet(name)
	if !ok {
		return false
	}
	_, err := profile.ParseMonthlyBudget(strings.TrimSpace(f["monthly_budget_usd"]))
	return err == nil
}

// agentProxyEnv starts this run's agent proxy when the router is on or the
// profile declares a monthly_budget_usd cap, and puts the session behind it. A
// session on Anthropic's own endpoint keeps it as its base URL and reaches it
// through the proxy as an HTTPS proxy; a session on any other endpoint gets the
// proxy as its base URL, which sends it on to that endpoint. Inside a Remote
// Control edge the edge's own proxy routes agents and enforces budgets instead.
// The run before it, if any, has already ended: its proxy is stopped here.
func (flow *proxySession) agentProxyEnv(name string, env []string, routerEnabled bool) []string {
	flow.swapAgents(nil).stop()
	metered := flow.routes.adapter.ticket.Metered()
	// A private adapter already meters at the provider connection. Only the
	// monthly gate, when configured, belongs in front of that adapter.
	nativeTicket := metered && flow.routes.adapter.guardedStop == nil
	fail := func(err error) []string {
		if metered {
			flow.env.err("cannot start the required budget proxy: " + err.Error())
			return nil
		}
		flow.env.log("agent proxy not started: " + err.Error())
		return env
	}
	if !agentProxyNeeded(flow, name, nativeTicket, routerEnabled && !metered) {
		return env
	}
	get := func(k string) string {
		if v, ok := wire.EnvGet(env, k); ok {
			return v
		}
		return os.Getenv(k)
	}
	o := agentproxy.Options{
		Profile:            name,
		ConfDir:            flow.env.dir,
		DisableRouting:     metered || !routerEnabled,
		OriginRecordsUsage: flow.routes.originRecordsUsage(name),
	}
	if nativeTicket {
		o.Ticket = shim.NewLaunchAllowance(flow.routes.adapter.ticket)
	}
	origin, native, err := agentProxyOrigin(env)
	if err != nil {
		return fail(err)
	}
	o.Origin = origin
	o.Upstream = netroute.HTTPSProxy(get)
	o.TLS = netroute.ExtraCAsFrom(get)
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
	h.startOriginWatch(flow.routes)
	addr := "http://127.0.0.1:" + strconv.Itoa(h.p.Port())
	return applyAgentProxyEnv(env, native, nativeTicket, addr, bundle, restore, h.p.Dir)
}

func agentProxyNeeded(flow *proxySession, name string, nativeTicket, routing bool) bool {
	daemonOrigin := flow.routes.hasDaemonSessionLease(name, true)
	if nativeTicket {
		return true
	}
	if inEdge() {
		return false
	}
	if daemonOrigin {
		return true
	}
	if routing {
		return true
	}
	return flow.hasMonthlyBudget(name)
}

func agentProxyOrigin(env []string) (*url.URL, bool, error) {
	base, _ := wire.EnvGet(env, "ANTHROPIC_BASE_URL")
	b, native := gatewayd.NativeBase(base)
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
			for _, key := range profile.ProxyExemptionEnv() {
				env = wire.WithEnvVar(env, key, "localhost,127.0.0.1,::1")
			}
		}
		env = wire.WithEnvVar(env, "HTTPS_PROXY", addr)
		env = wire.WithEnvVar(env, "https_proxy", addr)
		env = wire.WithEnvVar(env, "NODE_EXTRA_CA_CERTS", bundle)
	} else {
		env = wire.WithEnvVar(env, "ANTHROPIC_BASE_URL", addr)
	}
	// The proxy cannot serve a tether `thread: continue` request on a routed agent,
	// so the session turns it off as the edge path does (edgeEnv).
	env = wire.WithEnvVar(env, "CLAUDE_CODE_TETHER_LIVE", "0")
	env = wire.WithEnvVar(env, "CLAUDE_ENV_FILE", restore)
	return wire.WithEnvVar(env, agentproxy.DirEnv, dir)
}

// startAgentHop starts the proxy with o and writes the trust bundle the
// session gets: ccmorph's CA and the one the session already trusted.
func (flow *proxySession) startAgentHop(o agentproxy.Options, extra string) (*agentHop, string, error) {
	ca, err := agentproxy.LoadCA(filepath.Join(flow.env.dir, "agent-proxy"))
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &agentHop{
		run:    filepath.Join(paths.RunDir(flow.env.dir), paths.AgentProxyRunPrefix+strconv.Itoa(flow.env.launcherPID)),
		stopCh: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	if err := os.MkdirAll(h.run, 0o700); err != nil {
		cancel()
		return nil, "", err
	}
	// Registered before the proxy starts, so a TERM mid-start still removes the run dir.
	flow.swapAgents(h)
	bundle := append([]byte{}, ca.PEM...)
	if extra != "" {
		if b, err := paths.ReadRegularFile(extra); err == nil {
			bundle = append(append(bundle, '\n'), b...)
		}
	}
	bundlePath := filepath.Join(h.run, "ca-bundle.pem")
	if err := paths.AtomicWrite(paths.WriteIn{Path: bundlePath, Data: bundle, Mode: 0o600}); err != nil {
		flow.swapAgents(nil)
		cancel()
		os.RemoveAll(h.run)
		return nil, "", err
	}
	o.Dir = filepath.Join(h.run, "agents")
	o.Resolve = h.resolver(flow.env)
	if o.Origin != nil && flow.routes.hasDaemonSessionLease(o.Profile, false) {
		o.OriginFunc = h.originRefresher(flow.routes, o.Profile, o.Origin)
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
		cancel()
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
		fmt.Fprintf(&b, "[ -r %s ] && . %s\n", paths.ShellSingleQuote(h.origin.bashEnvTheirs), paths.ShellSingleQuote(h.origin.bashEnvTheirs))
	}
	backendEnv := profile.BackendEnv()
	for _, k := range append(slices.Clone(sessionKeys), profile.ProxyExemptionEnv()...) {
		if v, ok := wire.EnvGet(h.origin.bashEnvBase, k); ok {
			fmt.Fprintf(&b, "export %s=%s\n", k, paths.ShellSingleQuote(v))
		} else if v, ok := os.LookupEnv(k); ok && k != agentproxy.DirEnv && !slices.Contains(backendEnv, k) {
			// A backend key absent from the launch env is one `util claude-session`
			// cleared before exec: the session never had the launcher's value.
			fmt.Fprintf(&b, "export %s=%s\n", k, paths.ShellSingleQuote(v))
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

func (flow *adapterSession) hasDaemonSessionLease(name string, supervisedOnly bool) bool {
	flow.mu.Lock()
	defer flow.mu.Unlock()
	if flow.adapter.guardedStop != nil || flow.adapter.lease == nil || !flow.adapter.lease.Daemon || flow.adapter.profile != name {
		return false
	}
	return !supervisedOnly || flow.adapter.lease.Supervised
}

func (flow *adapterSession) originRecordsUsage(name string) bool {
	flow.mu.Lock()
	defer flow.mu.Unlock()
	if flow.adapter.profile != name {
		return false
	}
	if flow.adapter.guardedStop != nil {
		return true
	}
	return flow.adapter.lease != nil && !flow.adapter.lease.Native && flow.adapter.port != ""
}

// originRefresher keeps a daemon-backed gateway session's origin URL pointing
// at the live daemon's current port across ccmorph-serve restarts and upgrades.
// On the fast path (lease alive and no stale dial), it returns the current URL
// with zero I/O; when the lease died or a dial was refused, concurrent callers
// coalesce under h.origin.mu to re-acquire one session lease and update bash-env.sh.
func (h *agentHop) originRefresher(l *adapterSession, name string, initial *url.URL) func(*url.URL) (*url.URL, error) {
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
		newLease, ok := daemonclient.AcquireDaemonLeaseContext(agentproxy.ContextOrBackground(&h.mu, &h.ctx), daemonCore(l.env.libexec), Version, l.env.dir, l.env.profileDirs, name, model, daemonclient.RoleSession, pid, io.Discard)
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
		l.replaceAdapter(newLease).Close()
		cur = &next
		if len(h.origin.bashEnvBase) > 0 {
			h.origin.bashEnvBase = wire.WithEnvVar(h.origin.bashEnvBase, "ANTHROPIC_BASE_URL", next.String())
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
func (h *agentHop) startOriginWatch(l *adapterSession) {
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
	p, targets, cancel := h.p, h.targets, h.cancel
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if targets != nil {
		targets.Cancel()
	}
	if p != nil {
		p.Close()
	}
	if targets != nil {
		targets.Close()
	}
	h.watchWG.Wait()
	if h.run != "" {
		os.RemoveAll(h.run)
	}
}

// resolver only captures launch configuration; request goroutines own their uses
// through TargetCache, independently of the launcher's mutable session state.
func (h *agentHop) resolver(l *runtimeEnv) func(agentproxy.Pick) (agentproxy.Target, error) {
	return h.targetResolver(l, gatewayd.TargetCacheConfig{})
}

func (h *agentHop) targetResolver(l *runtimeEnv, cfg gatewayd.TargetCacheConfig) func(agentproxy.Pick) (agentproxy.Target, error) {
	cfg.StateDir, cfg.ProfileDirs, cfg.Core, cfg.CoreVersion = l.dir, l.profileDirs, daemonCore(l.libexec), Version
	cfg.LogPath, cfg.CacheGateway = logOrNull(l.logPath), true
	if cfg.GatewayIdle == 0 {
		cfg.GatewayIdle = idleSubagentHold
	}
	if cfg.Gateway == nil {
		launcherPID := l.launcherPID
		cfg.Gateway = func(ctx context.Context, t agentproxy.Target, pick agentproxy.Pick) (agentproxy.Target, func() bool, error) {
			return resolveSessionGateway(ctx, cfg, launcherPID, t, pick)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.targets == nil {
		h.targets = gatewayd.NewTargetCache(cfg)
		if h.stopped {
			h.targets.Close()
		}
	}
	return h.targets.Resolve
}

func resolveSessionGateway(ctx context.Context, cfg gatewayd.TargetCacheConfig, launcherPID int, t agentproxy.Target, pick agentproxy.Pick) (agentproxy.Target, func() bool, error) {
	lease, ok := daemonclient.AcquireDaemonLeaseContext(ctx, cfg.Core, cfg.CoreVersion, cfg.StateDir, cfg.ProfileDirs, pick.Word, gatewayd.AdapterModelHint(t, pick), daemonclient.RoleSubagent, launcherPID, io.Discard)
	if !ok {
		return agentproxy.Target{}, nil, fmt.Errorf("adapter for %s did not start", pick.Word)
	}
	if lease.Native {
		lease.Close()
		return t, lease.Dead, nil
	}
	if lease.Port == "" {
		lease.Close()
		return agentproxy.Target{}, nil, fmt.Errorf("adapter for %s named no port", pick.Word)
	}
	t.Base = &url.URL{Scheme: "http", Host: "127.0.0.1:" + lease.Port}
	t.RecordsUsage = true
	t.Release = lease.Close
	return t, lease.Dead, nil
}
