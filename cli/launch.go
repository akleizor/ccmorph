// Package cli is the `ccmorph` command in the core. `ccmorph-core launch` is the
// run loop that was zsh's _ccm_launch. It resolves the profile and model, starts
// the provider bridge or adapter, projects settings, runs Claude Code as a child
// with TERM/HUP forwarded, and relaunches on a hop's relay request. Each step it
// owns calls the same core verbs the zsh did, so their behaviour is unchanged.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// runtimeEnv owns the invocation paths, environment, terminal style, and log.
type runtimeEnv struct {
	dir, libDir, libexec, profileDirs, logPath, version string
	launcherPID                                         int
	env                                                 envCfg
	colors                                              palette
	claudeHelpMemo                                      *string
	profiles                                            profileStore
}

// profileStore owns profile reads, writes and their command-scoped memos.
type profileStore struct {
	env   *runtimeEnv
	cache *cacheState
}

// sessionState coordinates one launch and owns its child and resume state.
type sessionState struct {
	stopGate chan struct{} // binary semaphore held through external helper cleanup
	env      *runtimeEnv
	mu       *sync.Mutex
	routes   *adapterSession
	proxy    *proxySession
	run      *sessionRunState
}

// adapterSession owns the launch's backend holds and reachability observations.
type adapterSession struct {
	env      *runtimeEnv
	mu       *sync.Mutex
	adapter  *adapterState
	provider *providerState
}

// proxySession owns the local proxy and accesses the adapter session to refresh its origin.
type proxySession struct {
	env    *runtimeEnv
	routes *adapterSession
	state  *proxyState
}

type proxyState struct {
	mu     sync.Mutex
	agents *agentHop
}

// launchController dispatches CLI commands and drives the session entry point.
type launchController struct {
	env     *runtimeEnv
	session *sessionState
}

// newAdapterSession constructs the route-only session used by check and models.
func newAdapterSession(env *runtimeEnv) *adapterSession {
	return &adapterSession{env: env, mu: &sync.Mutex{}, adapter: &adapterState{}, provider: &providerState{}}
}

func bindSession(env *runtimeEnv, mu *sync.Mutex, adapter *adapterState, provider *providerState, run *sessionRunState, proxyState *proxyState) *sessionState {
	if adapter.ctx == nil {
		adapter.ctx, adapter.cancel = context.WithCancel(context.Background())
	}
	routes := &adapterSession{env: env, mu: mu, adapter: adapter, provider: provider}
	proxy := &proxySession{env: env, routes: routes, state: proxyState}
	return &sessionState{env: env, mu: mu, routes: routes, proxy: proxy, run: run, stopGate: make(chan struct{}, 1)}
}

func newLaunchController(env *runtimeEnv) *launchController {
	return &launchController{env: env, session: bindSession(env, &sync.Mutex{}, &adapterState{}, &providerState{}, &sessionRunState{}, &proxyState{})}
}

type envCfg struct {
	policy                                          string
	tuning, profileEnv, launchEnv, backend, mapping []string
	logSet                                          bool
}

type palette struct {
	red, yellow, bold, dim, accent, cyan, reset string
}

type cacheState struct {
	storeReads map[string]*storeMemo // one profile's store, parsed once per command (#478)
	confReads  map[string]*confMemo  // one profile's conf, parsed once per command (GH-561)
}

type adapterState struct {
	pid                      int
	lease                    *daemonclient.DaemonLease
	guardedStop              func()
	profile, port, modelHint string
	// ticket is the guarded launch's validated budget pair (issue #1285);
	// nil marks an ordinary launch. A guarded launch gets a private adapter,
	// never a shared one: the shared listener serves its profile unguarded,
	// and its allowance belongs to whoever started it.
	ticket   *budget.TicketBudget
	listings map[string]string // endpoint answers scoped to the launch pass
	ctx      context.Context
	cancel   context.CancelFunc
}

func (a *adapterSession) prepCtx() context.Context {
	a.mu.Lock()
	ctx := a.adapter.ctx
	a.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

type providerState struct {
	pid, td, auth, holder        string
	bridge                       *bridge.SharedBridge
	active, port, key, usageHook string
}

type sessionRunState struct {
	liveProfile string      // whose live lock this process holds (#205)
	probes      []*exec.Cmd // sizing probes this pass started, joined before it returns
	child       *os.Process
	forwarded   int
	notice      string
	chosen      map[string]bool
	ranClaude   bool   // claude started on the pass that just ran (else it never began)
	launched    string // the profile the pass that just ran resolved to, "" for none
	ended       string // the id of the session the exited claude recorded (#285)
	// where Claude Code told its SessionEnd hook that session's transcript is;
	// "" when it said nothing (#359)
	endedTranscript string

	// relayCrossed marks the pass that follows a hop onto another profile's
	// config: only there can first-run questions meet a person mid-session, so
	// only there does the launch say which answer is safe (#258).
	relayCrossed  bool
	activeSession *sessionRecord // non-nil only during an interactive runClaude pass
}

// relayNext is what one launch hands the driver when Claude Code exited for a hop.
// fresh marks a hop with no conversation to carry: the target starts a new one.
// reload marks an atomic `ccmorph reload` request that re-execs the installed binary.
type relayNext struct {
	args             []string
	profile, session string
	crossed, fresh   bool
	reload           bool
}

// Main runs one `ccmorph run`. Paths and env-key lists come from _CCMORPH_*
// when a caller exported them, else from defaults; the run's own state is
// _CCMORPH_LAUNCH_*.
func Main(args []string) int {
	l := newLauncherFromEnv()
	l.env.theme()
	return l.launchMain(args)
}

func (l *launchController) launchMain(args []string) int {
	// The caller's ticket-budget knobs (issue #1285). An unusable pair stops
	// the launch here — before any stage, adapter, bridge or child that could
	// spend anything exists. The shim enforces the pair; the launcher only
	// decides which paths a guarded launch may take (a private adapter, no
	// shared bridge, no hop).
	ticket, ticketErr := budget.ParseTicketBudget(os.LookupEnv)
	if ticketErr != nil {
		fmt.Fprintln(os.Stderr, "ccmorph: "+ticketErr.Error())
		return 1
	}
	l.session.routes.adapter.ticket = ticket
	if ticket != nil {
		// Only the private adapter child receives the checked pair.
		for _, k := range profile.TicketBudgetEnv() {
			os.Unsetenv(k)
		}
	}
	return l.runWithSignals(func() int {
		defer l.session.stopHelpers()
		return l.runLaunchMain(args, ticket)
	})
}

func (l *launchController) runWithSignals(fn func() int) int {
	l.session.mu.Lock()
	prevCtx, prevCancel := l.session.routes.adapter.ctx, l.session.routes.adapter.cancel
	ctx, cancel := context.WithCancel(context.Background())
	l.session.routes.adapter.ctx, l.session.routes.adapter.cancel = ctx, cancel
	l.session.mu.Unlock()
	defer func() {
		cancel()
		l.session.mu.Lock()
		l.session.routes.adapter.ctx, l.session.routes.adapter.cancel = prevCtx, prevCancel
		l.session.mu.Unlock()
	}()
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	stopSigs := make(chan struct{})
	sigExit := make(chan int, 1)
	mainDone := make(chan struct{})
	sigDone := make(chan struct{})
	defer func() {
		signal.Stop(sigs)
		close(stopSigs)
		<-sigDone
	}()
	go func() {
		defer close(sigDone)
		l.session.signals(sigs, stopSigs, mainDone, sigExit)
	}()

	done := make(chan int, 1)
	go func() {
		defer close(mainDone)
		done <- fn()
	}()
	select {
	case rc := <-done:
		if ctx.Err() != nil {
			return <-sigExit
		}
		return rc
	case rc := <-sigExit:
		return rc
	}
}

func (l *launchController) runLaunchMain(args []string, ticket *budget.TicketBudget) int {
	// One stage of the launch, for the zsh entry points and the tests.
	if rc, handled := dispatchLaunchStage(l, args, ticket); handled {
		return rc
	}
	profileName := os.Getenv("_CCMORPH_LAUNCH_PROFILE")
	interactive := os.Getenv("_CCMORPH_INTERACTIVE") == "1"
	native := os.Getenv("_CCMORPH_NATIVE_ARGS") == "1"
	for _, k := range []string{"_CCMORPH_LAUNCH_PROFILE", "_CCMORPH_INTERACTIVE", "_CCMORPH_NATIVE_ARGS"} {
		os.Unsetenv(k)
	}
	// The relay pass's origin: which profile the conversation came from, and the
	// session a failed switch must point back at.
	from, relaySession := "", ""
	for {
		l.session.run.ranClaude = false
		next, rc := l.launch(profileName, interactive, native, args)
		l.session.run.notice = ""
		if next == nil {
			// A relay pass that failed before claude began leaves the person at
			// the shell with the conversation on the profile it came from (#286).
			// Claude Code prints its own way back when it ran at all, so this is
			// only for the switch that never started.
			if from != "" && relaySession != "" && rc != 0 && !l.session.run.ranClaude && l.session.routes.prepCtx().Err() == nil {
				l.env.err("the switch to '" + profileName + "' did not finish; the conversation is still on '" + from + "'.")
				fmt.Fprintf(os.Stderr, "  Resume it there: ccmorph run %s --resume %s\n", from, relaySession)
			}
			return rc
		}
		if l.session.routes.adapter.ticket != nil {
			// A hop moves the conversation to another profile's route, which
			// this launch's allowance does not guard and its remaining total
			// does not describe: refuse rather than let the hop end the guard
			// (#1285). The conversation is intact on the profile it ran on.
			l.env.err("a guarded launch cannot hop to another profile. Reconcile spend, then run the target profile with its own ticket allowance.")
			return 1
		}
		from = l.session.run.launched
		args, profileName, interactive, native = next.args, next.profile, false, true
		relaySession = announceRelayNext(l.session, next)
	}
}

func dispatchLaunchStage(l *launchController, args []string, ticket *budget.TicketBudget) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	stage, ok := stages[args[0]]
	if !ok {
		return 0, false
	}
	if ticket.Metered() {
		l.env.err("a metered launch requires a full session; use ccmorph run <profile>")
		return 1, true
	}
	if usage, short := stageShort(args); short {
		fmt.Fprintln(os.Stderr, usage)
		return 2, true
	}
	return stage(l, args), true
}

func announceRelayNext(l *sessionState, next *relayNext) string {
	l.run.relayCrossed = next.crossed
	if next.reload {
		l.env.log("relay reload profile=" + next.profile + " session=" + next.session)
		label := next.profile
		if label == "" {
			label = "session"
		}
		fmt.Printf("\n%sccmorph:%s reloading %s%s%s...\n\n", l.env.colors.accent, l.env.colors.reset, l.env.colors.bold, label, l.env.colors.reset)
		l.stopHelpers()
		if err := (&verbCLI{env: l.env}).execInstalled(next); err != nil {
			l.env.log("relay reload exec fallback err=" + err.Error())
		}
		return next.session
	}
	if next.fresh {
		// No conversation to carry: one line says so, and the cache notice a
		// resume owes stays unsaid (#288).
		// If this pass cannot start either, there is no conversation to point
		// back at: --resume on the empty id would end at Claude Code's own
		// "No conversation found".
		l.env.log("relay fresh profile=" + next.profile + " session=" + next.session)
		fmt.Printf("\n%sccmorph:%s starting a new conversation as %s%s%s...\n\n", l.env.colors.accent, l.env.colors.reset, l.env.colors.bold, next.profile, l.env.colors.reset)
		return ""
	}
	l.env.log("relay resume profile=" + next.profile + " session=" + next.session)
	fmt.Printf("\n%sccmorph:%s resuming as %s%s%s...\n\n", l.env.colors.accent, l.env.colors.reset, l.env.colors.bold, next.profile, l.env.colors.reset)
	if next.crossed {
		l.run.notice = "ccmorph: switched backend — first turn may rebuild prompt cache."
	}
	return next.session
}

func newLauncherFromEnv() *launchController {
	l := &runtimeEnv{}
	l.profiles = profileStore{env: l, cache: &cacheState{}}
	c := newLaunchController(l)
	get := func(k string) string { v := os.Getenv(k); os.Unsetenv(k); return v }
	l.dir = get("_CCMORPH_DIR")
	l.libDir = get("_CCMORPH_LIB_DIR")
	l.libexec = get("_CCMORPH_LIBEXEC_DIR")
	l.profileDirs = get("_CCMORPH_PROFILE_DIRS")
	l.env.policy = get("_CCMORPH_CONTEXT_POLICY")
	l.logPath, l.env.logSet = os.LookupEnv("_CCMORPH_LOG")
	os.Unsetenv("_CCMORPH_LOG")
	l.env.tuning, l.env.profileEnv, l.env.launchEnv = profile.TuningEnv(), profile.ProfileEnv(), profile.LaunchEnv()
	l.env.backend, l.env.mapping = profile.BackendEnv(), profile.MappingEnv()
	c.session.run.notice = get("_CCMORPH_NOTICE")
	l.version = get("_CCMORPH_VERSION")
	l.defaultPaths()
	l.launcherPID, _ = strconv.Atoi(get("_CCMORPH_LAUNCHER_PID"))
	if l.launcherPID <= 0 {
		l.launcherPID = os.Getpid()
	}
	return c
}

// libexecForExecutable maps a resolved binary path to the install's libexec/
// directory. When bin/ccmorph is hard-linked to libexec/ccmorph-core, exe sits
// in <root>/bin; otherwise it sits directly in <root>/libexec.
func libexecForExecutable(exe string) string {
	dir := filepath.Dir(exe)
	if filepath.Base(dir) == "bin" {
		return filepath.Join(filepath.Dir(dir), "libexec")
	}
	return dir
}

// handoff is the _CCMORPH_* env fromEnv consumed, for a core child that reads it again.
func (l *runtimeEnv) handoff() []string {
	return []string{"_CCMORPH_DIR=" + l.dir, "_CCMORPH_LIB_DIR=" + l.libDir,
		"_CCMORPH_LIBEXEC_DIR=" + l.libexec, "_CCMORPH_PROFILE_DIRS=" + l.profileDirs,
		"_CCMORPH_CONTEXT_POLICY=" + l.env.policy, "_CCMORPH_LOG=" + l.logPath}
}

// defaultPaths fills what no caller handed over, so
// the core also runs on its own: state from the one profile-root ladder
// (paths.ProfileRoot, which carries the account-home fallback and the HOME
// re-export #138 put there), code beside this executable (libexec/ccmorph-core,
// with lib/ next to libexec/).
func (l *runtimeEnv) defaultPaths() {
	home := paths.Home() // $HOME, else the account's own, re-exported for every later reader
	if l.dir == "" {
		l.dir = paths.ProfileRoot()
	}
	if l.libexec == "" {
		l.libexec = defaultLibexec(l.libDir)
	}
	if l.libDir == "" {
		if l.libDir = os.Getenv("CCMORPH_LIB_DIR"); l.libDir == "" {
			l.libDir = filepath.Join(filepath.Dir(l.libexec), "lib")
		}
	}
	if l.profileDirs == "" {
		l.profileDirs = filepath.Join(l.dir, "profiles")
	}
	if l.version == "" { // cli.Version is the one place the version is written
		l.version = Version
	}
	if l.env.policy == "" {
		if l.env.policy = os.Getenv("CCMORPH_CONTEXT_POLICY"); l.env.policy == "" {
			l.env.policy = filepath.Join(home, ".agents/runtime/policies/context.json")
		}
	}
	if !l.env.logSet {
		tmp := os.Getenv("TMPDIR")
		if tmp == "" {
			tmp = "/tmp"
		}
		l.logPath = filepath.Join(tmp, fmt.Sprintf("ccmorph-%d.log", os.Getuid()))
	}
}

func defaultLibexec(libDir string) string {
	if libDir == "" {
		// An install named by CCMORPH_LIB_DIR keeps its own spelling of the
		// path (Homebrew's opt/ link, which outlives an upgrade); the
		// executable's resolved path would name the versioned Cellar.
		if v := os.Getenv("CCMORPH_LIB_DIR"); v != "" {
			return filepath.Join(filepath.Dir(v), "libexec")
		}
	}
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		return libexecForExecutable(exe)
	}
	return ""
}

// theme is _ccm_ui_theme: truecolor roles when stdout is a terminal.
func (l *runtimeEnv) theme() {
	if !isTTY(1) || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return
	}
	l.colors.bold, l.colors.dim, l.colors.reset = "\033[1m", "\033[2m", "\033[0m"
	l.colors.accent, l.colors.yellow, l.colors.red, l.colors.cyan = ui.RGB("d77757"), ui.RGB("ffc107"), ui.RGB("ff6b80"), ui.RGB("b1b9f9")
}

// signals is _ccm_launch's traps and _ccm_fork_forward's: while Claude Code
// runs it owns INT and QUIT (it shares the terminal's process group) and TERM
// and HUP are forwarded to it; before Claude Code starts, all four signals
// cancel in-flight pre-launch waits, stop helpers, and end this launch.
func (l *sessionState) signals(ch chan os.Signal, stop, mainDone <-chan struct{}, sigExit chan<- int) {
	for {
		var s os.Signal
		select {
		case <-stop:
			return
		case s = <-ch:
		}
		sig := s.(syscall.Signal)
		l.mu.Lock()
		child := l.run.child
		if child != nil {
			if sig == syscall.SIGINT || sig == syscall.SIGQUIT {
				l.mu.Unlock()
				continue
			}
			l.run.forwarded = int(sig)
			l.mu.Unlock()
			child.Signal(sig)
			continue
		}
		if l.routes.adapter.cancel != nil {
			l.routes.adapter.cancel()
		}
		l.mu.Unlock()
		if mainDone != nil {
			select {
			case <-mainDone:
			case <-time.After(3 * time.Second):
			}
		}
		l.mu.Lock()
		lateChild := l.run.child
		l.mu.Unlock()
		if lateChild != nil {
			_ = lateChild.Signal(syscall.SIGTERM)
		}
		l.stopHelpers()
		if sig != syscall.SIGQUIT {
			signal.Reset(sig)
			syscall.Kill(os.Getpid(), sig)
			time.Sleep(time.Second)
		}
		select {
		case sigExit <- 128 + int(sig):
		default:
		}
		return
	}
}

func (l *sessionState) stopHelpers() {
	l.stopGate <- struct{}{}
	defer func() { <-l.stopGate }()

	l.proxy.swapAgents(nil).stop()
	l.routes.providerStop()
	l.routes.adapterStop()
}

// swapAgents sets the agent proxy under the lock (the signal goroutine stops it
// too) and returns the one it replaced.
func (l *proxySession) swapAgents(h *agentHop) *agentHop {
	l.state.mu.Lock()
	defer l.state.mu.Unlock()
	old := l.state.agents
	l.state.agents = h
	return old
}

// try runs a util call whose failure must degrade a launch, never end it: a
// panic is a failed call, logged, as a crashed helper process once was.
func try[T any](l *runtimeEnv, what string, f func() T) (v T, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			l.log(fmt.Sprintf("panic in %s: %v\n%s", what, r, debug.Stack()))
			ok = false
		}
	}()
	return f(), true
}

func (l *runtimeEnv) err(msg string) {
	fmt.Fprintf(os.Stderr, "%sccmorph:%s %s\n", l.colors.red, l.colors.reset, msg)
	l.log("ERROR " + msg)
}

func (l *runtimeEnv) warn(msg string) {
	fmt.Fprintf(os.Stderr, "%sccmorph:%s %s\n", l.colors.yellow, l.colors.reset, msg)
	l.log("WARN " + msg)
}

// noteUnservedMappings names, once per launch and before Claude starts, every
// tier/helper mapping the route's live listing does not carry. A stale mapping
// is no reason to refuse the session — its other tiers still work — but every
// subagent or /model that uses that alias would answer the gateway's 400, so
// the line is said before it does (ops.UnservedMappings is the reader).
func (l *runtimeEnv) noteUnservedMappings(name, listing string) {
	conf := l.conf(name)
	for _, m := range ops.UnservedMappings(conf, listing) {
		l.warn(ops.UnservedMappingNote(name, conf, m))
	}
}

// log is _ccm_log: best effort, 0600, rotated to its last 500 lines past 100KB.
func (l *runtimeEnv) log(msg string) {
	if l.logPath == "" {
		return
	}
	l.logInit()
	f, err := os.OpenFile(l.logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return
	}
	fmt.Fprintf(f, "%s [%d] %s\n", time.Now().Format("2006-01-02 15:04:05.000"), l.launcherPID, msg)
	f.Close()
	if fi, err := os.Stat(l.logPath); err == nil && fi.Mode().IsRegular() && fi.Size() > 102400 {
		data, err := os.ReadFile(l.logPath)
		if err != nil {
			return
		}
		lines := strings.SplitAfter(string(data), "\n")
		if lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) > 500 {
			lines = lines[len(lines)-500:]
		}
		// NoChmod: the rotated log keeps the temp's own mode, as this write
		// always did. Best effort, like every step of log.
		_ = paths.AtomicWrite(paths.WriteIn{
			Path:    l.logPath,
			Temp:    filepath.Base(l.logPath) + ".",
			Data:    []byte(strings.Join(lines, "")),
			NoChmod: true,
		})
	}
}

// logInit creates the log 0600, and tightens an own regular file that is looser.
func (l *runtimeEnv) logInit() {
	fi, err := os.Lstat(l.logPath)
	if os.IsNotExist(err) {
		if f, err := os.OpenFile(l.logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			f.Close()
		}
		return
	}
	if err == nil && fi.Mode().IsRegular() && owned(fi) && fi.Mode().Perm()&0o077 != 0 {
		os.Chmod(l.logPath, fi.Mode().Perm()&^0o077)
	}
}

// runStore is a store operation: its text without trailing newlines and its status;
// reasons go to errw. A crash is status 2, as a crashed helper process gave. A save
// drops every memoized read — what it wrote is not what they saw; the store's own
// reads (#478) and the conf's (GH-561), since the save ops rewrite the conf.
func (l *profileStore) runStore(a store.StoreArgs, errw io.Writer) (string, int) {
	var wrote bool
	a.Wrote = &wrote
	type res struct {
		out string
		rc  int
	}
	r, ok := try(l.env, "config-store "+a.Op, func() res { out, rc := store.ConfigStore(a, errw); return res{out, rc} })
	if !ok || wrote {
		l.cache.storeReads = nil
		l.cache.confReads = nil
	}
	if !ok {
		return "", 2
	}
	return strings.TrimRight(r.out, "\n"), r.rc
}

// storeMemo is one profile's store as this command read it: every read answer,
// or the refusal a broken profile gave, held until a write drops it. The verbs
// stack three to six reads of one profile; all but the first are answered here (#478).
type storeMemo struct {
	read *store.StoreRead // nil when the read was refused
	why  string           // the refusal, as the store words it
}

// storeRead is the read half of the store, memoized per profile: one read and
// parse of the profile's files serves every get, model-settings and snapshot a
// command asks for. A refusal is kept too — a broken profile refuses every read
// the same way — and replayed worded as the store words it. A panic is not
// kept; the next read tries again, as each store call once did.
func (l *profileStore) storeRead(name string, errw io.Writer) (store.StoreRead, int) {
	if m, ok := l.cache.storeReads[name]; ok {
		if m.read == nil {
			fmt.Fprint(errw, m.why)
			return store.StoreRead{}, 1
		}
		return *m.read, 0
	}
	type answer struct {
		r   store.StoreRead
		err error
	}
	a, ok := try(l.env, "config-store read", func() answer { r, err := store.ConfigStoreRead(l.storeArgs("", name, "")); return answer{r, err} })
	if !ok {
		return store.StoreRead{}, 2
	}
	m := &storeMemo{}
	if a.err != nil {
		m.why = fmt.Sprintf("ccmorph: could not save/read configuration: %v\n", a.err)
	} else {
		m.read = &a.r
	}
	if l.cache.storeReads == nil {
		l.cache.storeReads = map[string]*storeMemo{}
	}
	l.cache.storeReads[name] = m
	if m.read == nil {
		fmt.Fprint(errw, m.why)
		return store.StoreRead{}, 1
	}
	return a.r, 0
}

// storeCall is the one way the cli reaches the store: a read op is answered from
// the per-profile memo, anything else runs the store — a save, which drops the
// memo so the next read sees what it wrote (#478).
func (l *profileStore) storeCall(verb, name, key string, errw io.Writer) (string, int) {
	switch verb {
	case "get", "model-settings", "snapshot":
		r, rc := l.storeRead(name, errw)
		if rc != 0 {
			return "", rc
		}
		switch verb {
		case "get":
			return r.Values[key], 0
		case "model-settings":
			return r.Projection, 0
		}
		return r.Snapshot, 0
	}
	return l.runStore(l.storeArgs(verb, name, key), errw)
}

func (l *profileStore) configStore(verb, name, key string) (string, int) {
	return l.storeCall(verb, name, key, os.Stderr)
}

func (l *profileStore) configStoreQ(verb, name, key string) (string, int) {
	return l.storeCall(verb, name, key, io.Discard)
}

func posInt(s string) (int64, bool) {
	if !ordjson.IsDigits(s) {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0
}

// envGet is the last value of key in an env list, as the zsh loops kept it.
func envGet(env []string, key string) (string, bool) { return wire.EnvGet(env, key) }

func envHas(env []string, key string) bool { _, ok := wire.EnvGet(env, key); return ok }

func envDrop(env []string, key string) []string { return wire.EnvDrop(env, key) }

// claudeHelp is the installed claude's --help, read once for the verb and arity tables.
func (l *runtimeEnv) claudeHelp() string {
	if l.claudeHelpMemo != nil {
		return *l.claudeHelpMemo
	}
	cmd := exec.Command("claude", "--help")
	cmd.Env = budget.WithoutTicketBudget(cmd.Environ())
	help, _ := cmd.Output()
	text := string(help)
	l.claudeHelpMemo = &text
	return text
}

// claudeArity is the option arity table the argv walkers read, from claudeHelp.
func (l *runtimeEnv) claudeArity() map[string]string { return claudeOptArities(l.claudeHelp()) }

// isTTY is whether fd is a terminal; a package var so a test can run the
// terminal launch's branch without one. The probe is util's, the one the
// router asks too, so the two answers cannot drift apart.
var isTTY = util.IsTerminal
