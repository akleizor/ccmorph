package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/proc"
)

// A Bash command in the session runs with the env the session had before the
// proxy: curl or Python never meet the proxy or its CA.
func TestBashChildrenGetTheSessionsOwnEnvBack(t *testing.T) {
	dir := t.TempDir()
	theirs := filepath.Join(dir, "theirs.sh")
	os.WriteFile(theirs, []byte("export THEIRS=kept\n"), 0o600)
	// Pin every key bashEnv may read from this process's env, so the test
	// runs the branches it means to on any machine, including one inside a
	// live ccmorph session (#973).
	t.Setenv("HTTPS_PROXY", "http://corp:3128")
	t.Setenv("CCMORPH_AGENT_PROXY", "/outer/agents")
	t.Setenv("ANTHROPIC_BASE_URL", "https://api.person.example")
	t.Setenv("CLAUDE_CODE_TETHER_LIVE", "1")
	// The person never set https_proxy: t.Setenv first so cleanup puts back
	// whatever the machine had, then unset it so the absent branch is the
	// one under test rather than whatever the operator exported.
	t.Setenv("https_proxy", "http://corp:3128")
	os.Unsetenv("https_proxy")
	h := &agentHop{run: dir}
	path, err := h.bashEnv([]string{"NODE_EXTRA_CA_CERTS=/corp/ca's.pem"}, theirs)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", `
export HTTPS_PROXY=http://127.0.0.1:1 https_proxy=http://127.0.0.1:1 NODE_EXTRA_CA_CERTS=/bundle ANTHROPIC_BASE_URL=x CCMORPH_AGENT_PROXY=/d CLAUDE_CODE_TETHER_LIVE=0
. "$1"; echo "$THEIRS|$HTTPS_PROXY|${https_proxy-unset}|$NODE_EXTRA_CA_CERTS|${ANTHROPIC_BASE_URL-unset}|${CCMORPH_AGENT_PROXY-unset}|${CLAUDE_CODE_TETHER_LIVE-unset}"`, "sh", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	// One field per line bashEnv writes, naming the branch it pins: THEIRS
	// comes from sourcing the person's own env file; HTTPS_PROXY and
	// comes from os.LookupEnv (restore-when-present); ANTHROPIC_BASE_URL is a
	// backend key claude-session clears, so it is unset though the process has it;
	// https_proxy is dropped because neither the session env nor the
	// process env has it (unset-when-absent); NODE_EXTRA_CA_CERTS comes
	// from the passed session env list; CCMORPH_AGENT_PROXY is the dir key,
	// which bashEnv never restores even though the process env has it;
	// CLAUDE_CODE_TETHER_LIVE gets back the person's own value.
	if got := strings.TrimSpace(string(out)); got != "kept|http://corp:3128|unset|/corp/ca's.pem|unset|unset|1" {
		t.Fatalf("Bash env: %s", got)
	}
}

// gatewayHopFixture is a launcher and agent hop for one gateway profile whose
// stand-in core starts a shared adapter and runs the real subagent route-hold.
func gatewayHopFixture(t *testing.T) (*launcher, *agentHop, string) {
	t.Helper()
	state, profiles := t.TempDir(), t.TempDir()
	conf := filepath.Join(state, "gw.conf")
	if err := os.WriteFile(conf, []byte("type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	core := filepath.Join(bin, "ccmorph-core")
	script := "#!/bin/sh\nif [ \"$1\" = util ]; then export CCMORPH_TEST_HOLD_USERS=1; exec " + shellQuote(coreCopy(t)) + " \"$@\"; fi\n" +
		"trap 'kill $!; exit 0' TERM; echo PORT=$$; sleep 60 & wait\n"
	if err := os.WriteFile(core, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles, libexec: bin}
	h := &agentHop{targets: map[string]*target{}}
	t.Cleanup(h.stop)
	return l, h, conf
}

type idleArm struct {
	d  time.Duration
	fn func()
}

// idleClock drives agentHop's idle timer and clock without sleeping.
type idleClock struct {
	now  time.Time
	arms []idleArm
}

func (c *idleClock) install(h *agentHop, idle time.Duration) {
	h.idleAfter = idle
	h.idleNow = func() time.Time { return c.now }
	h.idleAfterFunc = func(d time.Duration, fn func()) *time.Timer {
		c.arms = append(c.arms, idleArm{d: d, fn: fn})
		return nil
	}
}

func (c *idleClock) last(t *testing.T) idleArm {
	t.Helper()
	if len(c.arms) == 0 {
		t.Fatal("no idle timer was armed")
	}
	return c.arms[len(c.arms)-1]
}

func waitGone(pid int) bool {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if proc.Probe(pid) == proc.Gone {
			return true
		}
		time.Sleep(15 * time.Millisecond)
	}
	return proc.Probe(pid) == proc.Gone
}

func TestAnIdleSubagentAdapterIsReleasedAndReacquired(t *testing.T) {
	l, h, _ := gatewayHopFixture(t)
	clk := &idleClock{now: time.Unix(1000, 0)}
	const idleFor = 10 * time.Minute
	clk.install(h, idleFor)
	resolve := h.resolver(l)
	pick := agentproxy.Pick{Word: "gw", Model: "m1", Strict: true}

	t1, err := resolve(pick)
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	h.mu.Lock()
	if len(h.adapters) != 1 || h.targets["gw"] == nil {
		h.mu.Unlock()
		t.Fatalf("first resolve: adapters=%d targets=%d", len(h.adapters), len(h.targets))
	}
	firstPID := h.adapters[0].PID
	h.mu.Unlock()
	if proc.Probe(firstPID) != proc.Alive {
		t.Fatal("the subagent adapter is not alive while the request is active")
	}
	t1.Release()
	if got := clk.last(t); got.d != idleFor {
		t.Fatalf("idle timer = %v, want %v", got.d, idleFor)
	}

	// A later request restarts the idle window from its own completion.
	clk.now = clk.now.Add(idleFor / 2)
	t2, err := resolve(pick)
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	t2.Release()

	// Firing just before the window elapses since the last use must not release,
	// and must re-arm for the remaining time.
	clk.now = clk.now.Add(idleFor - time.Second)
	clk.last(t).fn()
	if next := clk.last(t); next.d != time.Second {
		t.Fatalf("early idle wake re-armed for %v, want 1s", next.d)
	}
	h.mu.Lock()
	cached := h.targets["gw"] != nil
	nHold := len(h.adapters)
	h.mu.Unlock()
	if !cached || nHold != 1 || proc.Probe(firstPID) != proc.Alive {
		t.Fatalf("released before the idle period elapsed: cached=%v adapters=%d", cached, nHold)
	}

	clk.now = clk.now.Add(time.Second)
	clk.last(t).fn()
	h.mu.Lock()
	cached = h.targets["gw"] != nil
	nHold = len(h.adapters)
	h.mu.Unlock()
	if cached || nHold != 0 {
		t.Fatalf("idle release left state: cached=%v adapters=%d", cached, nHold)
	}
	if !waitGone(firstPID) {
		t.Fatalf("released adapter %d still runs", firstPID)
	}

	// The next request transparently resolves again and acquires a fresh adapter.
	t3, err := resolve(pick)
	if err != nil {
		t.Fatalf("resolve after idle release: %v", err)
	}
	h.mu.Lock()
	reacquired := len(h.adapters) == 1 && h.targets["gw"] != nil
	newPID := 0
	if len(h.adapters) == 1 {
		newPID = h.adapters[0].PID
	}
	h.mu.Unlock()
	if !reacquired || newPID == firstPID || proc.Probe(newPID) != proc.Alive {
		t.Fatalf("re-acquisition did not start a fresh adapter: reacquired=%v pid=%d old=%d", reacquired, newPID, firstPID)
	}
	t3.Release()
}

func TestAnActiveSubagentAdapterIsNotReleasedWhileInFlight(t *testing.T) {
	l, h, _ := gatewayHopFixture(t)
	clk := &idleClock{now: time.Unix(2000, 0)}
	const idleFor = time.Minute
	clk.install(h, idleFor)
	resolve := h.resolver(l)
	pick := agentproxy.Pick{Word: "gw", Model: "m1", Strict: true}

	t1, err := resolve(pick)
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	h.mu.Lock()
	pid := h.adapters[0].PID
	h.mu.Unlock()
	t1.Release()

	t2, err := resolve(pick)
	if err != nil {
		t.Fatalf("resolve with pending idle timer: %v", err)
	}
	h.mu.Lock()
	target := h.targets["gw"]
	inFlight := 0
	if target != nil {
		inFlight = target.inFlight
	}
	nHold := len(h.adapters)
	h.mu.Unlock()
	if target == nil || inFlight != 1 || nHold != 1 {
		t.Fatalf("pending idle timer lost the target or hold: target=%v inFlight=%d adapters=%d", target != nil, inFlight, nHold)
	}

	// The armed timer fires past the first use's deadline while t2 is active.
	clk.now = clk.now.Add(idleFor + time.Minute)
	clk.last(t).fn()
	h.mu.Lock()
	stillCached := h.targets["gw"] == target
	stillHeld := !target.released && len(h.adapters) == 1
	h.mu.Unlock()
	if !stillCached || !stillHeld || proc.Probe(pid) != proc.Alive {
		t.Fatalf("idle timer released an in-flight target: cached=%v held=%v", stillCached, stillHeld)
	}

	// Once the in-flight request completes, a fresh idle window releases it.
	releasedAt := clk.now
	t2.Release()
	if got := clk.last(t); got.d != idleFor {
		t.Fatalf("post-drain idle timer = %v, want %v", got.d, idleFor)
	}
	clk.now = releasedAt.Add(idleFor)
	clk.last(t).fn()
	h.mu.Lock()
	stillCached = h.targets["gw"] != nil
	nHold = len(h.adapters)
	h.mu.Unlock()
	if stillCached || nHold != 0 || !waitGone(pid) {
		t.Fatalf("after drain and idle window: cached=%v adapters=%d", stillCached, nHold)
	}
}

func TestSessionExitReleasesAdapterWithPendingIdleTimer(t *testing.T) {
	l, h, _ := gatewayHopFixture(t)
	clk := &idleClock{now: time.Unix(3000, 0)}
	const idleFor = time.Minute
	clk.install(h, idleFor)
	resolve := h.resolver(l)

	tg, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1", Strict: true})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	h.mu.Lock()
	pid := h.adapters[0].PID
	h.mu.Unlock()
	tg.Release()
	pending := clk.last(t)
	before := len(clk.arms)

	h.stop()
	h.mu.Lock()
	nAdapters, nBridges := len(h.adapters), len(h.bridges)
	e := h.targets["gw"]
	released := e != nil && e.released
	h.mu.Unlock()
	if nAdapters != 0 || nBridges != 0 || !released {
		t.Fatalf("stop left holds: adapters=%d bridges=%d released=%v", nAdapters, nBridges, released)
	}
	if !waitGone(pid) {
		t.Fatalf("adapter %d still runs after stop", pid)
	}
	// A timer that fired after stop must not touch the stopped hop.
	clk.now = clk.now.Add(idleFor)
	pending.fn()
	h.mu.Lock()
	afterE := h.targets["gw"]
	afterAdapters := len(h.adapters)
	h.mu.Unlock()
	if len(clk.arms) != before || afterE != e || afterAdapters != 0 {
		t.Fatalf("stale idle callback changed stopped hop: arms %d->%d target=%v adapters=%d", before, len(clk.arms), afterE == e, afterAdapters)
	}
}

// Ending a target's idle hold is one step: idleGen++ reads an already-fired
// callback stale, and the pending timer is stopped and forgotten. A lifecycle
// path (stop, rearm, idle release, eviction) that stops the timer without
// bumping the generation — or bumps it while leaving the timer armed — lets a
// stale callback release a live target's hold. All four paths repeated the
// idiom by hand, so one drifting copy was enough; the idiom now lives only in
// cancelIdleLocked, and this gate reads the package's sources so the four
// copies cannot return (#1627).
func TestIdleHoldEndsOnlyThroughItsLifecycleHelper(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var helper *ast.FuncDecl
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
		for _, d := range file.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "cancelIdleLocked" {
				helper = fn
			}
		}
	}
	if helper == nil {
		t.Fatal("no cancelIdleLocked in package cli: ending the idle hold is duplicated across the lifecycle paths, where one drifted copy releases a live target's hold; fix: move idleGen++ and the timer stop/clear into cancelIdleLocked and call it from every path (#1627)")
	}
	// token.Pos runs across every file in the FileSet, so this window names
	// the helper itself and no same-numbered line of another file.
	lo, hi := helper.Pos(), helper.End()
	stops, bumps := 0, 0
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				return true
			}
			inside := n.Pos() >= lo && n.Pos() < hi
			switch x := n.(type) {
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Stop" {
					return true
				}
				if recv, ok := sel.X.(*ast.SelectorExpr); !ok || recv.Sel.Name != "idleTimer" {
					return true
				}
				stops++
				if !inside {
					t.Errorf("%s stops an idle timer outside cancelIdleLocked; end the idle hold by calling cancelIdleLocked instead (#1627)", fset.Position(x.Pos()))
				}
			case *ast.IncDecStmt:
				if sel, ok := x.X.(*ast.SelectorExpr); !ok || sel.Sel.Name != "idleGen" {
					return true
				}
				bumps++
				if !inside {
					t.Errorf("%s bumps idleGen outside cancelIdleLocked; invalidating a fired callback without stopping its timer (or the reverse) leaves a stale callback that releases a live target — end the hold with cancelIdleLocked instead (#1627)", fset.Position(x.Pos()))
				}
			}
			return true
		})
	}
	// The scan passes vacuously if the helper's own halves go missing: both
	// must still be inside it, or nothing ends the hold at all.
	if stops == 0 {
		t.Fatal("cancelIdleLocked stops no timer: ending the idle hold must stop and clear the pending timer (#1627)")
	}
	if bumps == 0 {
		t.Fatal("cancelIdleLocked bumps no idleGen: ending the idle hold must read an already-fired callback stale (#1627)")
	}
}

// TestAgentHopStopWaitsForOriginWatch proves agentHop.stop joins an in-flight
// startOriginWatch refresh before removing h.run, so teardown cannot race a
// background reconnect writing into the run or state directory.
func TestAgentHopStopWaitsForOriginWatch(t *testing.T) {
	runDir := filepath.Join(t.TempDir(), "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lost := make(chan struct{})
	inRefresh := make(chan struct{})
	releaseRefresh := make(chan struct{})
	refreshWriteErr := make(chan error, 1)

	l := &launcher{daemonLease: &daemonLease{daemon: true, lost: lost}}
	h := &agentHop{
		run:    runDir,
		stopCh: make(chan struct{}),
		originRefresh: func(*url.URL) (*url.URL, error) {
			close(inRefresh)
			<-releaseRefresh
			refreshWriteErr <- os.WriteFile(filepath.Join(runDir, "bash-env.sh"), []byte("# ok\n"), 0o600)
			return nil, nil
		},
	}
	h.startOriginWatch(l)
	close(lost)
	<-inRefresh

	stopDone := make(chan struct{})
	go func() {
		h.stop()
		close(stopDone)
	}()
	for !h.isStopped() {
		runtime.Gosched()
	}
	select {
	case <-stopDone:
		close(releaseRefresh)
		t.Fatal("agentHop.stop returned before in-flight originWatch refresh exited")
	default:
	}

	close(releaseRefresh)
	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("agentHop.stop hung after originWatch refresh completed")
	}
	if err := <-refreshWriteErr; err != nil {
		t.Fatalf("in-flight refresh write raced h.run removal: %v", err)
	}
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Fatalf("h.run still exists after stop(): err=%v", err)
	}
}
