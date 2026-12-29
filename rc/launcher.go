package rc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	RehandNotHeld      = 3
	edgeReadyTimeout   = 20 * time.Second
	edgeHealthInterval = 15 * time.Second
	edgeDialTimeout    = 5 * time.Second
	proxyStopGrace     = 5 * time.Second
	handoffTimeout     = 5 * time.Second // the proxy looks for handoffs every 500ms
	startupPoll        = 100 * time.Millisecond
)

func nativeRuntime(coreVersion string, stdout, stderr io.Writer) (*Runtime, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	rt, err := NewRuntime(exe, stdout, stderr)
	if err != nil {
		return nil, err
	}
	// ResolveInstall's defaults are relative to the legacy add-on. Native
	// entrypoints already run inside the core, including when invoked by link.
	rt.CorePath = exe
	rt.CoreVersion = coreVersion
	rt.install.ResolvedCore = (InstallPaths{CorePath: exe}).ResolvedCore()
	return rt, nil
}

func rcArgError(err error, stdout, stderr io.Writer) int {
	if e, ok := err.(interface {
		io.WriterTo
		ExitCode() int
	}); ok {
		if e.ExitCode() == 0 {
			_, _ = e.WriteTo(stdout)
		} else {
			_, _ = e.WriteTo(stderr)
		}
		return e.ExitCode()
	}
	fmt.Fprintln(stderr, err)
	return RefusalExitCode
}

func raiseNofile() error {
	const nofile = 65536 // the shared proxy inherits launchd's soft limit otherwise
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		return err
	}
	if want := min(nofile, limit.Max); limit.Cur < want {
		limit.Cur = want
		return syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit)
	}
	return nil
}

func launcherSignalContext() (context.Context, context.CancelFunc) {
	var signals []os.Signal
	// Always subscribe to INT and TERM; leave other inherited ignores in place.
	for _, sig := range proc.TermSignals() {
		if sig == syscall.SIGINT || sig == syscall.SIGTERM || !signal.Ignored(sig) {
			signals = append(signals, sig)
		}
	}
	return signal.NotifyContext(context.Background(), signals...)
}

// Main runs the native ccmorph-rc entrypoint. On a successful host launch it
// replaces itself with Claude, preserving the PID that owns the private edge.
func Main(argv []string, coreVersion string, stdout, stderr io.Writer) int {
	ctx, stop := launcherSignalContext()
	defer stop()
	if code, handled := runPrintEnv(ctx, argv, stdout, stderr); handled {
		return code
	}
	args, err := ParseLauncherArgs(argv)
	if err != nil {
		return rcArgError(err, stdout, stderr)
	}
	rt, err := nativeRuntime(coreVersion, stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph-rc:", err)
		return RefusalExitCode
	}
	code, err := (&launcherSession{rt: rt, env: NewEnvSession(rt), bridge: newLogicalPath(rt.EdgesRoot()).parent().String()}).run(ctx, args)
	if err != nil {
		fmt.Fprintln(rt.Stderr, "ccmorph-rc:", err)
		return RefusalExitCode
	}
	return code
}

func runPrintEnv(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, bool) {
	if len(argv) == 0 {
		return 0, false
	}
	mode := argv[0]
	if mode != "--print-strip-env" && mode != "--print-session-env" && mode != "--print-route-env" {
		return 0, false
	}
	rt, err := nativeRuntime("", stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph-rc:", err)
		return RefusalExitCode, true
	}
	if err := execPrintEnv(ctx, NewEnvSession(rt), argv, stdout); err != nil {
		fmt.Fprintln(stderr, "ccmorph-rc:", err)
		return RefusalExitCode, true
	}
	return 0, true
}

func execPrintEnv(ctx context.Context, env *EnvSession, argv []string, stdout io.Writer) error {
	switch argv[0] {
	case "--print-strip-env":
		names, err := env.StripEnv(ctx)
		if err != nil {
			return err
		}
		for _, n := range names {
			fmt.Fprintln(stdout, n)
		}
		return nil
	case "--print-route-env":
		if len(argv) != 2 {
			return errors.New("--print-route-env requires <route>")
		}
		routeEnv, err := env.ResolveRoute(ctx, argv[1])
		if err != nil {
			return err
		}
		return writeJSONLine(stdout, routeEnv)
	case "--print-session-env":
		routeEnv, err := resolvePrintSessionRoute(ctx, env, argv)
		if err != nil {
			return err
		}
		out, err := env.SessionEnv(ctx, envMap(env.baseEnvSlice()), routeEnv, false, nil)
		if err != nil {
			return err
		}
		return writeJSONLine(stdout, out)
	}
	return nil
}

func resolvePrintSessionRoute(ctx context.Context, env *EnvSession, argv []string) (map[string]string, error) {
	if len(argv) != 2 {
		return nil, errors.New("--print-session-env requires <route|json>")
	}
	if strings.HasPrefix(argv[1], "{") {
		var routeEnv map[string]string
		if err := json.Unmarshal([]byte(argv[1]), &routeEnv); err != nil {
			return nil, err
		}
		return routeEnv, nil
	}
	return env.ResolveRoute(ctx, argv[1])
}

func writeJSONLine(w io.Writer, v any) error {
	b, _ := json.Marshal(v)
	fmt.Fprintln(w, string(b))
	return nil
}

type launcherSession struct {
	rt     *Runtime
	env    *EnvSession
	bridge string
}

func (s *launcherSession) run(ctx context.Context, args LauncherArgs) (int, error) {
	if args.unswitch.Unswitch != "" {
		path, err := SessionInferencePath(s.bridge, args.unswitch.Unswitch)
		if err != nil {
			return 0, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: session %s follows every host's inference again\n", args.unswitch.Unswitch)
		return 0, nil
	}
	account := args.Account
	if account == "" {
		var err error
		account, err = DefaultAccount(s.rt.StateRoot(), func(line string) { fmt.Fprintln(s.rt.Stderr, line) })
		if err != nil {
			return 0, errors.New(strings.TrimPrefix(err.Error(), "ccmorph-rc: "))
		}
	}
	if err := raiseNofile(); err != nil {
		return 0, fmt.Errorf("raise open-file limit: %w", err)
	}
	if args.Switch {
		return s.switchRoute(ctx, args, account)
	}
	p, err := ReadProfile(s.rt.StateRoot(), account)
	if err != nil {
		return 0, err
	}
	if p.Type != "sub" {
		return 0, fmt.Errorf("%q is not a Claude account profile", account)
	}
	p, err = ReadProfile(s.rt.StateRoot(), args.Route)
	if err != nil {
		return 0, err
	}
	if p.Type == "sub" {
		return 0, fmt.Errorf("%q is a Claude account profile; the route must serve an endpoint", args.Route)
	}
	args.RouteModels = args.RouteModels || p.Type == "provider"
	overrides := ParseTierOverrides(args.Tiers)
	if args.Edge {
		// Keep the fixed port across restarts, including a rollback to Python.
		port := 47100 + int(crc32.ChecksumIEEE([]byte(args.Route))%800)
		return 0, s.serveEdge(ctx, args, overrides, port)
	}
	return 0, s.execHost(ctx, args, account, overrides)
}

func (s *launcherSession) execHost(ctx context.Context, args LauncherArgs, account string, overrides map[string]string) error {
	claude, err := exec.LookPath("claude")
	if err != nil {
		return errors.New("claude not found on PATH")
	}
	accountEnv, err := s.env.ProfileEnv(ctx, account, "")
	if err != nil {
		return err
	}
	accountDir := accountEnv["CLAUDE_CONFIG_DIR"]
	if accountDir == "" {
		return fmt.Errorf("no config dir for %q", account)
	}
	base := envMap(s.env.baseEnvSlice())
	var edge EdgeRecord
	if !args.Debug {
		edge, _ = servingEdge(s.rt.EdgesRoot(), args.Route)
	}
	if !edge.Port.Set {
		var proxy *edgeProcess
		edge, proxy, err = s.ownEdge(ctx, args, overrides, 0)
		if err != nil {
			return err
		}
		defer proxy.stop() // runs only if preparation or exec fails
	}
	env, err := s.env.SessionEnv(ctx, base, edge.RouteEnv.Value, args.RouteModels, overrides)
	if err != nil {
		return err
	}
	env["CLAUDE_CONFIG_DIR"] = accountDir
	env["HTTPS_PROXY"] = "http://" + loopback(edge.Port.Value)
	env["NO_PROXY"] = "localhost,127.0.0.1,::1"
	env["NODE_EXTRA_CA_CERTS"] = edge.CA.Value
	env["CLAUDE_CODE_PLUGIN_DIRS"], err = s.env.PluginDirs(ctx, env)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := SeedTrust(accountDir, cwd); err != nil {
		return err
	}
	command := []string{claude, "-p", "--model", "sonnet", "Reply with exactly: rc-bridge-ok"}
	if !args.Probe {
		if err := KeepHost(accountDir, cwd, args.Passthrough, s.rt.Now); err != nil {
			return err
		}
		command = append([]string{claude, "remote-control"}, args.Passthrough...)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: Remote Control as %q, inference via %q (%s)\n", account, args.Route, profile.RedactURL(edge.Upstream.Value))
	return syscall.Exec(claude, command, envMapToSlice(env))
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, item := range env {
		if key, value, ok := strings.Cut(item, "="); ok {
			m[key] = value
		}
	}
	return m
}

func servingEdge(edges, route string) (EdgeRecord, bool) {
	raw := agentproxy.RouteEdge(edges, route) // validates identity, listening port and CA
	if raw == nil {
		return EdgeRecord{}, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return EdgeRecord{}, false
	}
	edge, err := DecodeEdgeRecord(b)
	return edge, err == nil
}

func loopback(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

func (s *launcherSession) serveEdge(ctx context.Context, args LauncherArgs, overrides map[string]string, port int) error {
	edge, proxy, err := s.ownEdge(ctx, args, overrides, port)
	if err != nil {
		return err
	}
	defer proxy.stop()
	port = edge.Port.Value
	path := newLogicalPath(s.rt.EdgesRoot()).join(agentproxy.EdgeName(args.Route) + ".json").String()
	if err := WriteStateRecord(path, edge, AtomicWriteOptions{MkdirMode: PrivateDirMode, Guard: ctx.Err}); err != nil {
		return err
	}
	fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: shared edge for %q on %s (%s)\n", args.Route, loopback(port), profile.RedactURL(edge.Upstream.Value))
	tick := time.NewTicker(edgeHealthInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-proxy.done:
			return errors.New("shared edge proxy stopped; exiting so it is restarted")
		case <-tick.C:
			if err := edgeDown(ctx, port, edge.Upstream.Value); err != nil {
				return err
			}
		}
	}
}

func edgeDown(ctx context.Context, port int, upstream string) error {
	if !tcpAnswers(ctx, loopback(port), edgeDialTimeout) {
		return errors.New("shared edge proxy stopped answering")
	}
	u, err := url.Parse(upstream)
	if err != nil || u.Hostname() == "" {
		return errors.New("shared edge has an invalid upstream")
	}
	n := u.Port()
	if n == "" {
		switch u.Scheme {
		case "http":
			n = "80"
		case "https":
			n = "443"
		}
	}
	address := net.JoinHostPort(u.Hostname(), n)
	if !tcpAnswers(ctx, address, edgeDialTimeout) {
		return fmt.Errorf("shared edge upstream %s stopped answering", address)
	}
	return nil
}

func tcpAnswers(ctx context.Context, address string, timeout time.Duration) bool {
	conn, err := (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

type edgeProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (p *edgeProcess) stop() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(proxyStopGrace)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (s *launcherSession) ownEdge(ctx context.Context, args LauncherArgs, overrides map[string]string, port int) (EdgeRecord, *edgeProcess, error) {
	routeEnv, key, err := s.resolveEndpoint(ctx, args.Route, os.Getpid(), "")
	if err != nil {
		return EdgeRecord{}, nil, err
	}
	p, err := ReadProfile(s.rt.StateRoot(), args.Route)
	if err != nil {
		return EdgeRecord{}, nil, err
	}
	base := envMap(s.env.baseEnvSlice())
	proxyEnv, err := s.env.AdapterEnv(ctx, base)
	if err != nil {
		return EdgeRecord{}, nil, err
	}
	upstream, direct, err := NewAdapterSession(s.rt).ProviderEndpoint(args.Route, routeEnv)
	if err != nil {
		return EdgeRecord{}, nil, err
	}
	s.edgeDaemonEnv(proxyEnv, p.Model, !direct)
	if !direct {
		// Gateway routes lease the adapter from the single ccmorph daemon.
		// Prewarm the lease so the detached edge-proxy acquires it quickly;
		// the edge process itself holds the lease while it runs.
		lease, ok := daemonclient.AcquireDaemonLeaseContext(ctx, s.rt.CorePath, s.rt.CoreVersion, s.rt.StateRoot(), filepath.Join(s.rt.StateRoot(), "profiles"), args.Route, p.Model, daemonclient.RoleSubagent, os.Getpid(), s.rt.Stderr)
		if !ok {
			if err := ctx.Err(); err != nil {
				return EdgeRecord{}, nil, err
			}
			return EdgeRecord{}, nil, fmt.Errorf("route profile %q: adapter did not start (see %s)", args.Route, daemonclient.DaemonLogPath(s.rt.StateRoot()))
		}
		defer lease.Close()
	}
	tiers, models := EdgeTiers(base, routeEnv, args.RouteModels, overrides), PinnedModelMap(routeEnv)
	if err := os.MkdirAll(s.bridge, PrivateDirMode); err != nil {
		return EdgeRecord{}, nil, err
	}
	if err := s.sweepOrphans(ctx); err != nil {
		return EdgeRecord{}, nil, err
	}
	started, _ := agentproxy.ProcStarted(os.Getpid())
	rec, proxy, err := s.startProxy(ctx, args, port, upstream, key, started, proxyEnv, tiers, models)
	if err != nil {
		return EdgeRecord{}, nil, err
	}
	safe := make(RouteEnv)
	for _, k := range append(ModelEnvKeys(), RouteEnvKeys()...) {
		if v, ok := routeEnv[k]; ok {
			safe[k] = v
		}
	}
	rec.RouteEnv = Some(safe)
	return rec, proxy, nil
}

// edgeDaemonEnv gives every edge the daemon connection settings so a
// direct-route edge can still take a daemon-backed handoff later. Only
// leaseRoute selects whether the edge leases its initial upstream at startup.
func (s *launcherSession) edgeDaemonEnv(proxyEnv map[string]string, model string, leaseRoute bool) {
	proxyEnv["RC_DAEMON_CORE"] = s.rt.CorePath
	proxyEnv["RC_DAEMON_STATE"] = s.rt.StateRoot()
	proxyEnv["RC_DAEMON_PROFILES"] = filepath.Join(s.rt.StateRoot(), "profiles")
	proxyEnv["RC_ROUTE_MODEL"] = model
	if leaseRoute {
		proxyEnv["RC_DAEMON_LEASE"] = "1"
	} else {
		delete(proxyEnv, "RC_DAEMON_LEASE")
	}
}

func (s *launcherSession) resolveEndpoint(ctx context.Context, route string, owner int, started string) (map[string]string, string, error) {
	routeEnv, err := s.env.ResolveRoute(ctx, route)
	if err != nil {
		return nil, "", err
	}
	if err := RetireRouteWithStart(s.rt.CorePath, owner, started, routeEnv["CCMORPH_ROUTE_HANDLE"]); err != nil {
		return nil, "", err
	}
	key := routeEnv["ANTHROPIC_API_KEY"]
	if key == "" {
		return nil, "", fmt.Errorf("route profile %q has no key", route)
	}
	if routeEnv["ANTHROPIC_BASE_URL"] == "" {
		return nil, "", fmt.Errorf("route profile %q has no endpoint", route)
	}
	return routeEnv, key, nil
}

type proxyReadyExpect struct {
	childPID   int
	wantPort   int
	daemonMode bool
	upstream   string
	ca         string
	keyFile    string
}

func writeTempKeyFile(dir, pattern, key string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	_, writeErr := io.WriteString(f, key)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (s *launcherSession) configureProxyEnv(env map[string]string, args LauncherArgs, pid int, started, upstream, keyPath string, tiers, models map[string]string) bool {
	t, _ := json.Marshal(tiers)
	m, _ := json.Marshal(models)
	daemonMode := env["RC_DAEMON_LEASE"] == "1"
	if daemonMode {
		delete(env, "RC_UPSTREAM")
	} else {
		env["RC_UPSTREAM"] = upstream
	}
	env["RC_KEY_FILE"] = keyPath
	env["RC_PARENT_PID"], env["RC_PARENT_STARTED"] = strconv.Itoa(pid), started
	env["RC_TIERS"], env["RC_MODEL_MAP"] = string(t), string(m)
	env["RC_INFERENCE"], env["RC_ROUTE_PROFILE"] = InferencePath(s.bridge), args.Route
	delete(env, "RC_LOG")
	if args.Debug {
		env["RC_LOG"] = newLogicalPath(s.bridge).join("debug.log").String()
	}
	return daemonMode
}

func parseProxyReadiness(data []byte, want proxyReadyExpect) (int, string, bool, error) {
	line, rest, ok := strings.Cut(string(data), "\n")
	if !ok {
		return 0, "", false, nil
	}
	var childPID, actualPort int
	if n, _ := fmt.Sscanf(line, "READY pid=%d port=%d", &childPID, &actualPort); n != 2 ||
		childPID != want.childPID || actualPort < 1 || actualPort > 65535 || (want.wantPort != 0 && want.wantPort != actualPort) {
		return 0, "", false, errors.New("proxy gave an invalid readiness line")
	}
	resolvedUpstream := want.upstream
	if want.daemonMode {
		upLine, _, ok := strings.Cut(rest, "\n")
		if !ok {
			return 0, "", false, nil
		}
		got, isUp := strings.CutPrefix(upLine, "UPSTREAM ")
		u, err := url.Parse(got)
		if !isUp || err != nil || u.Host == "" {
			return 0, "", false, errors.New("proxy gave an invalid upstream line")
		}
		resolvedUpstream = got
	}
	return actualPort, resolvedUpstream, true, nil
}

func waitProxyReady(ctx context.Context, child *edgeProcess, readyPath string, want proxyReadyExpect) (int, string, error) {
	wait, cancel := context.WithTimeout(ctx, edgeReadyTimeout)
	defer cancel()
	actualPort := want.wantPort
	resolvedUpstream := want.upstream
	err := pollUntil(wait, child.done, func() (bool, error) {
		b, _ := ReadRecordBytes(readyPath, MaxRecordBytes)
		gotPort, gotUpstream, complete, err := parseProxyReadiness(b, want)
		if !complete || err != nil {
			return false, err
		}
		if !tcpAnswers(wait, loopback(gotPort), time.Second) {
			return false, nil
		}
		if _, err := os.Stat(want.ca); err != nil {
			return false, fmt.Errorf("proxy CA: %w", err)
		}
		if _, err := os.Stat(want.keyFile); !errors.Is(err, os.ErrNotExist) {
			return false, errors.New("proxy did not consume the route key")
		}
		actualPort, resolvedUpstream = gotPort, gotUpstream
		return true, nil
	})
	return actualPort, resolvedUpstream, err
}

func (s *launcherSession) startProxy(ctx context.Context, args LauncherArgs, port int, upstream, key, started string, env, tiers, models map[string]string) (rec EdgeRecord, proxy *edgeProcess, err error) {
	if err := ctx.Err(); err != nil {
		return rec, nil, err
	}
	pid := os.Getpid()
	tag := agentproxy.StartTag(started)
	keyPath, err := writeTempKeyFile(s.bridge, fmt.Sprintf("route-key.%d.%s.*", pid, tag), key)
	if err != nil {
		return rec, nil, err
	}
	defer os.Remove(keyPath)
	ready, err := os.CreateTemp(s.bridge, fmt.Sprintf("proxy-ready.%d.%s.*", pid, tag))
	if err != nil {
		return rec, nil, err
	}
	defer os.Remove(ready.Name())
	defer ready.Close()
	if err := os.MkdirAll(s.rt.LogRoot(), PrivateDirMode); err != nil {
		return rec, nil, err
	}
	log, err := os.OpenFile(newLogicalPath(s.rt.LogRoot()).join("proxy-"+agentproxy.EdgeName(args.Route)+".log").String(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, PrivateFileMode)
	if err != nil {
		return rec, nil, err
	}
	defer log.Close()
	caDir := newLogicalPath(s.bridge).join("edge-ca")
	ca := caDir.join("ca.pem").String()
	daemonMode := s.configureProxyEnv(env, args, pid, started, upstream, keyPath, tiers, models)
	cmd := exec.Command(s.rt.CorePath, "edge-proxy", "--listen", loopback(port), "--ca-dir", caDir.String())
	cmd.Env, cmd.Stdout, cmd.Stderr = envMapToSlice(env), ready, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return rec, nil, err
	}
	child := &edgeProcess{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(child.done) }()
	defer func() {
		if err != nil {
			_ = os.Remove(keyPath)
			child.stop()
		}
	}()
	actualPort, resolvedUpstream, err := waitProxyReady(ctx, child, ready.Name(), proxyReadyExpect{
		childPID: cmd.Process.Pid, wantPort: port, daemonMode: daemonMode, upstream: upstream, ca: ca, keyFile: keyPath,
	})
	if err != nil {
		return rec, nil, fmt.Errorf("proxy startup: %w (see %s)", err, log.Name())
	}
	return EdgeRecord{PID: Some(pid), Port: Some(actualPort), CA: Some(ca), Upstream: Some(resolvedUpstream),
		Route: Some(args.Route), Tiers: Some(TierMap(tiers)), ModelMap: Some(ModelMap(models))}, child, nil
}

func pollUntil(ctx context.Context, childDone <-chan struct{}, ready func() (bool, error)) error {
	tick := time.NewTicker(startupPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-childDone:
			return errors.New("child exited before becoming ready")
		default:
		}
		if ok, err := ready(); ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-childDone:
			return errors.New("child exited before becoming ready")
		case <-tick.C:
		}
	}
}

func (s *launcherSession) sweepOrphans(ctx context.Context) error {
	unlock, err := SwitchLock(ctx, s.bridge)
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := os.ReadDir(s.bridge)
	if err != nil {
		return err
	}
	for _, e := range entries {
		s.sweepBridgeEntry(e)
	}
	return nil
}

func (s *launcherSession) sweepBridgeEntry(e os.DirEntry) {
	name := e.Name()
	path := newLogicalPath(s.bridge).join(name).String()
	if strings.HasPrefix(name, "switch-") && strings.HasSuffix(name, ".tmp") && !e.IsDir() {
		// Under SwitchLock no switch is mid-stage, so any switch-*.tmp is a crashed key orphan.
		_ = os.Remove(path)
		return
	}
	if strings.HasPrefix(name, "switch-") && strings.HasSuffix(name, ".json") {
		sweepStaleSwitchJSON(path)
		return
	}
	sweepPIDArtifact(e, path)
}

func sweepStaleSwitchJSON(path string) {
	b, err := ReadRecordBytes(path, MaxRecordBytes)
	if err != nil {
		return
	}
	rec, decodeErr := DecodeHandoffRecord(b)
	pid := rec.Edge.Value
	if now, ok := agentproxy.ProcStarted(pid); decodeErr != nil || pid <= 0 || proc.Probe(pid) == proc.Gone || (ok && now != rec.EdgeStarted.Value) {
		_ = os.Remove(path)
	}
}

func sweepPIDArtifact(e os.DirEntry, path string) {
	parts := strings.SplitN(e.Name(), ".", 4)
	if len(parts) < 3 || !slices.Contains([]string{"route-key", "proxy-ready", "held", "served", "taken"}, parts[0]) {
		return
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil || pid <= 0 || e.IsDir() {
		return
	}
	if pidArtifactGone(pid, parts) {
		_ = os.Remove(path)
	}
}

func pidArtifactGone(pid int, parts []string) bool {
	gone := proc.Probe(pid) == proc.Gone
	if !hasArtifactStartTag(parts) {
		return gone
	}
	if _, hexErr := hex.DecodeString(parts[2]); hexErr == nil {
		if now, ok := agentproxy.ProcStarted(pid); ok {
			return agentproxy.StartTag(now) != parts[2]
		}
	}
	return gone
}

func hasArtifactStartTag(parts []string) bool {
	if len(parts) != 4 || parts[2] == "unknown" {
		return false
	}
	if parts[0] == "route-key" || parts[0] == "proxy-ready" {
		return true
	}
	return parts[0] == "taken" && strings.HasSuffix(parts[3], ".json") && len(parts[2]) == 16
}

type switchHandoffs struct {
	publish []func() error
	cleanup []func()
	owner   int
	started string
}

func (h switchHandoffs) close() {
	for _, fn := range h.cleanup {
		fn()
	}
}

func validateSwitchRoute(args LauncherArgs, account string) error {
	parts := strings.Split(args.Route, ",")
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return fmt.Errorf("invalid inference profile list %q", args.Route)
		}
		if len(parts) > 1 && (p == wordAccount || p == account) {
			return fmt.Errorf("%q cannot be combined in a fallback chain", p)
		}
	}
	if args.Rehand && len(parts) > 1 {
		return errors.New("--rehand takes a single profile")
	}
	return nil
}

func (s *launcherSession) acquireSwitchTarget(ctx context.Context, args LauncherArgs) (string, *int, error) {
	if args.Session != "" {
		path, err := SessionInferencePath(s.bridge, args.Session)
		if err != nil {
			return "", nil, errors.New(strings.TrimPrefix(err.Error(), "ccmorph-rc: "))
		}
		return path, nil, nil
	}
	path := InferencePath(s.bridge)
	if args.Rehand {
		return path, nil, nil
	}
	n, err := TakeTicket(ctx, path)
	if err != nil {
		return "", nil, err
	}
	return path, &n, nil
}

func (s *launcherSession) prepareSwitchHandoffs(ctx context.Context, targets []string, account string) (switchHandoffs, error) {
	if len(targets) == 0 {
		return switchHandoffs{}, nil
	}
	n, edge := agentproxy.SwitchEdge(s.rt.EdgesRoot())
	if n != 1 {
		return switchHandoffs{}, fmt.Errorf("--switch needs exactly one live shared edge, found %d", n)
	}
	if edge == nil {
		return switchHandoffs{}, errors.New("the start of the live shared edge cannot be read; nothing was switched")
	}
	res := switchHandoffs{
		owner:   int(edge["pid"].(float64)),
		started: edge["started"].(string),
	}
	for _, target := range targets {
		write, cleanup, err := s.prepareHandoff(ctx, target, account, res.owner, res.started)
		if err != nil {
			res.close()
			return switchHandoffs{}, err
		}
		if cleanup != nil {
			res.cleanup = append(res.cleanup, cleanup)
		}
		if write != nil {
			res.publish = append(res.publish, write)
		}
	}
	return res, nil
}

func (s *launcherSession) writeAccountTiers(ctx context.Context, account string) error {
	tiers, ok := s.env.GetTiers(ctx, account)
	if !ok {
		tiers = map[string]string{}
	}
	return WriteStateRecord(newLogicalPath(s.bridge).join("account-tiers.json").String(),
		accountTierRecord(tiers), AtomicWriteOptions{Guard: ctx.Err})
}

func publishSwitchHandoffs(targets []string, handoffs switchHandoffs) error {
	if len(targets) > 0 {
		if now, ok := agentproxy.ProcStarted(handoffs.owner); !ok || now != handoffs.started {
			return errors.New("shared edge was replaced while this switch ran")
		}
	}
	for _, write := range handoffs.publish {
		if err := write(); err != nil {
			return err
		}
	}
	return nil
}

func (s *launcherSession) commitSwitch(ctx context.Context, args LauncherArgs, account, path, word string, ticket *int, targets []string, handoffs switchHandoffs) error {
	unlock, err := SwitchLock(ctx, s.bridge)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if ticket != nil {
		late, err := Overtaken(ctx, *ticket, path)
		if err != nil {
			return err
		}
		if late {
			return s.overtaken(path, word)
		}
	}
	if word == wordAccount {
		if err := s.writeAccountTiers(ctx, account); err != nil {
			return err
		}
	}
	if err := publishSwitchHandoffs(targets, handoffs); err != nil {
		return err
	}
	if args.Rehand {
		fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: the live edge's proxy holds %q again\n", args.Route)
		return nil
	}
	return s.landSwitch(ctx, args, path, word, ticket)
}

func (s *launcherSession) landSwitch(ctx context.Context, args LauncherArgs, path, word string, ticket *int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	landed, err := Land(ctx, word, ticket, path)
	if err != nil {
		return err
	}
	if !landed {
		return s.overtaken(path, word)
	}
	who := "every host's"
	if args.Session != "" {
		who = "session " + args.Session + "'s"
	}
	fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: %s inference now goes to %q from the next turn\n", who, args.Route)
	return nil
}

func (s *launcherSession) switchRoute(ctx context.Context, args LauncherArgs, account string) (int, error) {
	if err := validateSwitchRoute(args, account); err != nil {
		return 0, err
	}
	path, ticket, err := s.acquireSwitchTarget(ctx, args)
	if err != nil {
		return 0, err
	}
	word := InferenceWord(s.rt.EdgesRoot(), args.Route, account)
	targets := ChainTargets(word)
	if args.Rehand && !slices.Equal(targets, []string{args.Route}) {
		fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: %q is the %q word now; nothing to hand over\n", args.Route, word)
		return RehandNotHeld, nil
	}
	// Resolve the endpoints before taking the publish lock. A later switch
	// that needs no sidecar must be able to land while this one starts it.
	handoffs, err := s.prepareSwitchHandoffs(ctx, targets, account)
	if err != nil {
		return 0, err
	}
	defer handoffs.close()
	return 0, s.commitSwitch(ctx, args, account, path, word, ticket, targets, handoffs)
}

type accountTierRecord TierMap

func (accountTierRecord) isStateRecord()                 {}
func (r accountTierRecord) MarshalJSON() ([]byte, error) { return TierMap(r).MarshalJSON() }

func (s *launcherSession) overtaken(path, word string) error {
	live := ReadInference(path)
	if live != word {
		return fmt.Errorf("a switch started after this one landed first (%s); nothing was switched", live)
	}
	fmt.Fprintf(s.rt.Stderr, "ccmorph-rc: a later switch already landed %q\n", word)
	return nil
}

func (s *launcherSession) heldID(target string, owner int, started string) string {
	held, err := ReadStateRecord[HeldRecord](newLogicalPath(s.bridge).join(fmt.Sprintf("held.%d.json", owner)).String())
	if err != nil || held.Edge.Value != owner || held.EdgeStarted.Value != started {
		return ""
	}
	return held.Profiles.Value[target].Value
}

func (s *launcherSession) handoffCurrent(upPath, target string, owner int, started, core string, tiers map[string]string, tiersOK bool, models map[string]string) bool {
	// A readable ledger alone does not mean the current proxy took the handoff.
	idHeld := s.heldID(target, owner, started)
	if idHeld == "" {
		return false
	}
	up, _ := ReadStateRecord[UpRecord](upPath)
	if up.Hand.Value != idHeld || up.Edge.Value != owner || up.EdgeStarted.Value != started {
		return false
	}
	if (up.Tiers.Value != nil) != tiersOK || !maps.Equal(up.Tiers.Value, tiers) || !maps.Equal(up.ModelMap.Value, models) {
		return false
	}
	if core != "" && up.Core.Value != core {
		return false
	}
	return UpstreamListening(up.Upstream.Value)
}

func (s *launcherSession) buildHandoffRecord(ctx context.Context, target, model string, owner int, started string) (HandoffRecord, *daemonclient.DaemonLease, error) {
	routeEnv, key, err := s.resolveEndpoint(ctx, target, owner, started)
	if err != nil {
		return HandoffRecord{}, nil, err
	}
	upstream, direct, err := NewAdapterSession(s.rt).ProviderEndpoint(target, routeEnv)
	if err != nil {
		return HandoffRecord{}, nil, err
	}
	hand := HandoffRecord{
		Key:         Some(key),
		Tiers:       Some(PinnedTiers(routeEnv)),
		ModelMap:    Some(PinnedModelMap(routeEnv)),
		Edge:        Some(owner),
		EdgeStarted: Some(started),
	}
	var prewarm *daemonclient.DaemonLease
	if direct {
		hand.Upstream = Some(upstream)
	} else {
		// Gateway routes lease the adapter from the single ccmorph daemon. The
		// lease is prewarmed here so the edge's Take is fast; the edge process
		// acquires and holds its own lease when it takes the handoff.
		lease, ok := daemonclient.AcquireDaemonLeaseContext(ctx, s.rt.CorePath, s.rt.CoreVersion, s.rt.StateRoot(), filepath.Join(s.rt.StateRoot(), "profiles"), target, model, daemonclient.RoleSubagent, owner, s.rt.Stderr)
		if !ok {
			if err := ctx.Err(); err != nil {
				return HandoffRecord{}, nil, err
			}
			return HandoffRecord{}, nil, fmt.Errorf("route profile %q: adapter did not start (see %s)", target, daemonclient.DaemonLogPath(s.rt.StateRoot()))
		}
		prewarm = lease
		hand.Upstream = Some("http://127.0.0.1:" + lease.Port)
		hand.Daemon = Some(true)
		hand.Model = Some(model)
	}
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		if prewarm != nil {
			prewarm.Close()
		}
		return HandoffRecord{}, nil, err
	}
	hand.ID = Some(hex.EncodeToString(token[:]))
	return hand, prewarm, nil
}

func (s *launcherSession) prepareHandoff(ctx context.Context, target, account string, owner int, started string) (func() error, func(), error) {
	p, err := ReadProfile(s.rt.StateRoot(), target)
	if err != nil {
		return nil, nil, err
	}
	if p.Type == "sub" {
		return nil, nil, fmt.Errorf("%q is a Claude account profile, but the hosts sign in as %q", target, account)
	}
	tiers, tiersOK := s.env.GetTiers(ctx, target)
	models, _ := s.env.GetModelMap(ctx, target)
	if models == nil {
		models = map[string]string{}
	}
	upPath := newLogicalPath(s.bridge).join("up-" + agentproxy.EdgeName(target) + ".json").String()
	core := ""
	if p.BridgeCoreStamped {
		core = (InstallPaths{CorePath: s.rt.CorePath}).CoreStamp()
	}
	if s.handoffCurrent(upPath, target, owner, started, core, tiers, tiersOK, models) {
		return nil, nil, nil
	}
	hand, prewarm, err := s.buildHandoffRecord(ctx, target, p.Model, owner, started)
	if err != nil {
		return nil, nil, err
	}
	up := UpRecord{
		Edge:        Some(owner),
		EdgeStarted: Some(started),
		Upstream:    hand.Upstream,
		Tiers:       Some(TierMap(tiers)),
		ModelMap:    Some(ModelMap(models)),
		Hand:        hand.ID,
	}
	if core != "" {
		up.Core = Some(core)
	}
	var cleanup func()
	if prewarm != nil {
		cleanup = prewarm.Close
	}
	return func() error {
		if prewarm != nil {
			defer prewarm.Close()
		}
		if now, ok := agentproxy.ProcStarted(owner); !ok || now != started {
			return errors.New("shared edge was replaced while this switch ran")
		}
		if err := s.deliverHandoff(ctx, target, hand); err != nil {
			return err
		}
		return WriteStateRecord(upPath, up, AtomicWriteOptions{})
	}, cleanup, nil
}

func (s *launcherSession) deliverHandoff(ctx context.Context, target string, hand HandoffRecord) error {
	path := newLogicalPath(s.bridge).join("switch-" + target + ".json").String()
	if err := WriteHandoffRecord(path, hand, AtomicWriteOptions{Guard: ctx.Err}); err != nil {
		return err
	}
	defer os.Remove(path) // only our payload can occupy this name under the switch lock
	wait, cancel := context.WithTimeout(ctx, handoffTimeout)
	defer cancel()
	if err := pollUntil(wait, nil, func() (bool, error) {
		_, err := os.Stat(path)
		return errors.Is(err, os.ErrNotExist) && s.heldID(target, hand.Edge.Value, hand.EdgeStarted.Value) == hand.ID.Value, nil
	}); err != nil {
		return fmt.Errorf("the edge's proxy did not take %q: %w; nothing was switched", target, err)
	}
	return nil
}
