package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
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
	install := t.TempDir()
	libexec, bin := filepath.Join(install, "libexec"), filepath.Join(install, "bin")
	for _, d := range []string{libexec, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	core := filepath.Join(bin, "ccmorph")
	script := "#!/bin/sh\n" + fakeDaemonExec(t, state) +
		"if [ \"$1\" = --internal ] && [ \"$2\" = util ]; then export CCMORPH_TEST_HOLD_USERS=1; exec " + paths.ShellSingleQuote(coreCopy(t)) + " \"$@\"; fi\n" +
		"trap 'kill $!; exit 0' TERM; echo PORT=$$; sleep 60 & wait\n"
	if err := os.WriteFile(core, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, profileDirs: profiles, libexec: libexec}
	h := &agentHop{}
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

func (c *idleClock) config(idle time.Duration) gatewayd.TargetCacheConfig {
	return gatewayd.TargetCacheConfig{
		GatewayIdle: idle,
		Now:         func() time.Time { return c.now },
		AfterFunc: func(d time.Duration, fn func()) *time.Timer {
			c.arms = append(c.arms, idleArm{d: d, fn: fn})
			return nil
		},
	}
}

func fakeAdapterPID(t *testing.T, target agentproxy.Target) int {
	t.Helper()
	pid, err := strconv.Atoi(target.Base.Port()) // the fixture publishes $$ as PORT
	if err != nil {
		t.Fatal(err)
	}
	return pid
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
	resolve := h.targetResolver(l.runtimeEnv(), clk.config(idleFor))
	pick := agentproxy.Pick{Word: "gw", Model: "m1", Strict: true}

	t1, err := resolve(pick)
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	firstPID := fakeAdapterPID(t, t1)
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
	if proc.Probe(firstPID) != proc.Alive {
		t.Fatal("adapter released before the idle period elapsed")
	}

	clk.now = clk.now.Add(time.Second)
	clk.last(t).fn()
	if !waitGone(firstPID) {
		t.Fatalf("released adapter %d still runs", firstPID)
	}

	// The next request transparently resolves again and acquires a fresh adapter.
	t3, err := resolve(pick)
	if err != nil {
		t.Fatalf("resolve after idle release: %v", err)
	}
	newPID := fakeAdapterPID(t, t3)
	if newPID == firstPID || proc.Probe(newPID) != proc.Alive {
		t.Fatalf("re-acquisition did not start a fresh adapter: pid=%d old=%d", newPID, firstPID)
	}
	t3.Release()
}

func TestAnActiveSubagentAdapterIsNotReleasedWhileInFlight(t *testing.T) {
	l, h, _ := gatewayHopFixture(t)
	clk := &idleClock{now: time.Unix(2000, 0)}
	const idleFor = time.Minute
	resolve := h.targetResolver(l.runtimeEnv(), clk.config(idleFor))
	pick := agentproxy.Pick{Word: "gw", Model: "m1", Strict: true}

	t1, err := resolve(pick)
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	pid := fakeAdapterPID(t, t1)
	t1.Release()

	t2, err := resolve(pick)
	if err != nil {
		t.Fatalf("resolve with pending idle timer: %v", err)
	}
	if got := fakeAdapterPID(t, t2); got != pid {
		t.Fatalf("adapter changed on a second use: %d -> %d", pid, got)
	}
	// The armed callback races with cancellation while t2 is active.
	clk.now = clk.now.Add(idleFor + time.Minute)
	clk.last(t).fn()
	if proc.Probe(pid) != proc.Alive {
		t.Fatal("idle timer released an in-flight target")
	}

	// Once the in-flight request completes, a fresh idle window releases it.
	releasedAt := clk.now
	t2.Release()
	if got := clk.last(t); got.d != idleFor {
		t.Fatalf("post-drain idle timer = %v, want %v", got.d, idleFor)
	}
	clk.now = releasedAt.Add(idleFor)
	clk.last(t).fn()
	if !waitGone(pid) {
		t.Fatalf("adapter %d still runs after drain and idle window", pid)
	}
}

func TestSessionExitReleasesAdapterWithPendingIdleTimer(t *testing.T) {
	l, h, _ := gatewayHopFixture(t)
	clk := &idleClock{now: time.Unix(3000, 0)}
	const idleFor = time.Minute
	resolve := h.targetResolver(l.runtimeEnv(), clk.config(idleFor))

	tg, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1", Strict: true})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	pid := fakeAdapterPID(t, tg)
	tg.Release()
	pending := clk.last(t)
	before := len(clk.arms)

	h.stop()
	if !waitGone(pid) {
		t.Fatalf("adapter %d still runs after stop", pid)
	}
	// A timer that fired after stop must not touch the stopped hop.
	clk.now = clk.now.Add(idleFor)
	pending.fn()
	if _, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1"}); len(clk.arms) != before || err == nil {
		t.Fatalf("stale idle callback changed stopped hop: arms %d->%d err=%v", before, len(clk.arms), err)
	}
}

func TestAgentHopStopJoinsActiveTargetReleaseAudit23(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: started\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "gw.conf"), []byte("type=apikey\nbase_url="+upstream.URL+"\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idleArmed, released := make(chan struct{}), make(chan struct{})
	h := &agentHop{}
	resolve := h.targetResolver((&launcher{dir: state}).runtimeEnv(), gatewayd.TargetCacheConfig{
		Gateway: func(_ context.Context, target agentproxy.Target, _ agentproxy.Pick) (agentproxy.Target, func() bool, error) {
			target.Base = base
			return target, func() bool { return false }, nil
		},
		AfterFunc: func(time.Duration, func()) *time.Timer {
			close(idleArmed)
			return nil
		},
	})
	ca, err := agentproxy.LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := agentproxy.Start(ca, agentproxy.Options{Dir: t.TempDir(), Origin: base, Logf: t.Logf,
		Resolve: func(pick agentproxy.Pick) (agentproxy.Target, error) {
			target, err := resolve(pick)
			if err == nil {
				release := target.Release
				target.Release = func() {
					time.Sleep(250 * time.Millisecond)
					release()
					close(released)
				}
			}
			return target, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.p = p
	defer h.stop()

	marker := agentproxy.NewPinMarker()
	if err := agentproxy.LeaveMarkedPick(p.Dir, "s1", marker, agentproxy.Pick{Word: "gw", Model: "m1"}); err != nil {
		t.Fatal(err)
	}
	prompt, err := json.Marshal(agentproxy.AppendPinMarker("keep streaming", marker))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(p.Port())+"/v1/messages",
		strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":`+string(prompt)+`}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(agentproxy.AgentHeader, "a1")
	req.Header.Set(agentproxy.SessionHeader, "s1")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || h.targets.InFlight() != 1 {
		t.Fatalf("expected one active borrower, status = %s, borrowers = %d", resp.Status, h.targets.InFlight())
	}

	h.stop()
	select {
	case <-released:
	default:
		t.Fatal("hop stopped before the active borrower released its target")
	}
	select {
	case <-idleArmed:
	default:
		t.Fatal("cache closed before the borrower returned its target")
	}
	if _, err := io.Copy(io.Discard, resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("active stream was not force-closed: %v", err)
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

	l := &launcher{adapter: adapterState{lease: daemonclient.NewDaemonLease(0, "", lost, nil)}}
	h := &agentHop{
		run:    runDir,
		stopCh: make(chan struct{}),
		origin: agentOrigin{refresh: func(*url.URL) (*url.URL, error) {
			close(inRefresh)
			<-releaseRefresh
			refreshWriteErr <- os.WriteFile(filepath.Join(runDir, "bash-env.sh"), []byte("# ok\n"), 0o600)
			return nil, nil
		}},
	}
	h.startOriginWatch(l.runner().routes)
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

func startHopTestDaemon(t *testing.T, ports map[string]int) (state, profiles, libexec string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	state = filepath.Join(home, ".config", "ccmorph")
	profiles = filepath.Join(state, "profiles")
	install := t.TempDir()
	libexec = filepath.Join(install, "libexec")
	binDir := filepath.Join(install, "bin")
	for _, d := range []string{state, profiles, libexec, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CCMORPH_DIR", state)
	t.Setenv("CCMORPH_AGENT_PROXY", "")
	if err := os.WriteFile(filepath.Join(state, "router.json"), []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name := range ports {
		conf := "type=apikey\nbase_url=https://" + name + ".invalid\napi_key=sk-" + name + "\nmodel=m1\n"
		if err := os.WriteFile(filepath.Join(state, name+".conf"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "native.conf"), []byte("type=token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	coreScript := "#!/bin/sh\nif [ \"$1\" = --internal ] && [ \"$2\" = util ] && [ \"$3\" = claude-session ]; then\n  if [ -n \"$HOP_ENV_DUMP\" ] && [ -r \"$8\" ]; then tr '\\0' '\\n' < \"$8\" > \"$HOP_ENV_DUMP\"; fi\n  sleep 0.1\nfi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "ccmorph"), []byte(coreScript), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := newDaemonServer(state, profiles, true, func(string, ...any) {})
	srv.startInst = func(opts adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: opts.Profile, Port: ports[opts.Profile]}, nil
	}
	if err := srv.StartControl(); err != nil {
		t.Fatalf("StartControl: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
		<-srv.Done()
	})
	return state, profiles, libexec
}

func waitDaemonSessionProfile(t *testing.T, stateDir string, pid int, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if got := daemonclient.DaemonSessionProfile(stateDir, pid); got == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("daemon session for pid %d = %q, want %q (all=%v)", pid, daemonclient.DaemonSessionProfile(stateDir, pid), want, daemonclient.DaemonSessions(stateDir))
}

// TestRunLaunchHopStopsOriginWatchBeforeAdapterRebind verifies that runLaunch
// stops the previous pass's agentHop (joining startOriginWatch) as soon as
// runClaude returns, so hopping to native or another gateway never lets the
// old watcher race adapterStop() and re-acquire or clobber the new session.
func TestRunLaunchHopStopsOriginWatchBeforeAdapterRebind(t *testing.T) {
	const (
		portA = 41001
		portB = 41002
	)
	for _, tc := range []struct {
		name         string
		target       string
		needsAdapter bool
		wantPort     string
		wantProfile  string
	}{
		{name: "gateway-to-native", target: "native", needsAdapter: false, wantPort: "", wantProfile: ""},
		{name: "gateway-to-gateway", target: "b", needsAdapter: true, wantPort: strconv.Itoa(portB), wantProfile: "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, profiles, libexec := startHopTestDaemon(t, map[string]int{"a": portA, "b": portB})
			envDump := filepath.Join(t.TempDir(), "pass1.env")
			t.Setenv("HOP_ENV_DUMP", envDump)

			pid := os.Getpid()
			t.Setenv("_CCMORPH_DIR", state)
			t.Setenv("_CCMORPH_PROFILE_DIRS", profiles)
			t.Setenv("_CCMORPH_LIBEXEC_DIR", libexec)
			t.Setenv("_CCMORPH_LAUNCHER_PID", strconv.Itoa(pid))
			flow := newLauncherFromEnv()
			defer flow.session.stopHelpers()

			planA := launchPlan{
				name:         "a",
				opensSession: true,
				needsAdapter: true,
				penv:         []string{"ANTHROPIC_BASE_URL=https://a.invalid", "ANTHROPIC_API_KEY=sk-a"},
				model:        launchPlanModel{defaultID: "m1"},
				relayFile:    filepath.Join(t.TempDir(), "relay-a"),
			}
			if _, rc := flow.runLaunch(&planA); rc != 0 {
				t.Fatalf("pass 1 (a) rc = %d, want 0", rc)
			}
			flow.session.proxy.state.mu.Lock()
			leakedAgents := flow.session.proxy.state.agents
			flow.session.proxy.state.mu.Unlock()
			if leakedAgents != nil {
				t.Fatal("pass 1 left agentHop active after runClaude returned")
			}
			seen, err := os.ReadFile(envDump)
			if err != nil || !strings.Contains(string(seen), "CCMORPH_AGENT_PROXY=") {
				t.Fatalf("pass 1 did not start agentHop (env=%q, err=%v)", string(seen), err)
			}

			var planNext launchPlan
			if tc.needsAdapter {
				planNext = launchPlan{
					name:         tc.target,
					opensSession: true,
					needsAdapter: true,
					penv:         []string{"ANTHROPIC_BASE_URL=https://b.invalid", "ANTHROPIC_API_KEY=sk-b"},
					model:        launchPlanModel{defaultID: "m1"},
					relayFile:    filepath.Join(t.TempDir(), "relay-b"),
				}
			} else {
				planNext = launchPlan{
					name:         tc.target,
					opensSession: true,
					needsAdapter: false,
					penv:         []string{"CLAUDE_CODE_OAUTH_TOKEN=tok-native"},
					relayFile:    filepath.Join(t.TempDir(), "relay-native"),
				}
			}
			if _, rc := flow.runLaunch(&planNext); rc != 0 {
				t.Fatalf("pass 2 (%s) rc = %d, want 0", tc.target, rc)
			}

			flow.session.routes.mu.Lock()
			gotProfile := flow.session.routes.adapter.profile
			gotPort := flow.session.routes.adapter.port
			flow.session.routes.mu.Unlock()
			if gotProfile != tc.wantProfile || gotPort != tc.wantPort {
				t.Fatalf("post-hop adapter = (%q, %q), want (%q, %q)", gotProfile, gotPort, tc.wantProfile, tc.wantPort)
			}
			waitDaemonSessionProfile(t, state, pid, tc.wantProfile)

			flow.session.stopHelpers()
			waitDaemonSessionProfile(t, state, pid, "")
		})
	}
}

func TestAdapterStartClosesDisplacedLease(t *testing.T) {
	state, profiles, libexec := startHopTestDaemon(t, map[string]int{"a": 41011, "b": 41012})
	pid := os.Getpid()
	l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, launcherPID: pid}
	routes := l.runner().routes
	defer routes.adapterStop()

	if !routes.adapterStart("a", "m1") {
		t.Fatal("adapterStart(a) failed")
	}
	waitDaemonSessionProfile(t, state, pid, "a")

	if !routes.adapterStart("b", "m1") {
		t.Fatal("adapterStart(b) failed")
	}
	waitDaemonSessionProfile(t, state, pid, "b")

	routes.adapterStop()
	waitDaemonSessionProfile(t, state, pid, "")
}

// TestAgentHopStopCancelsInFlightOriginAcquire verifies that agentHop.stop()
// cancels an in-flight AcquireDaemonLeaseContext inside startOriginWatch and
// returns promptly even when the replacement adapter takes a long time to start.
func TestAgentHopStopCancelsInFlightOriginAcquire(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	state := filepath.Join(home, ".config", "ccmorph")
	profiles := filepath.Join(state, "profiles")
	install := t.TempDir()
	libexec := filepath.Join(install, "libexec")
	binDir := filepath.Join(install, "bin")
	for _, d := range []string{state, profiles, libexec, binDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "a.conf"), []byte("type=apikey\nbase_url=https://a.invalid\napi_key=sk-a\nmodel=m1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "ccmorph"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	inStart := make(chan struct{})
	releaseStart := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseStart:
		default:
			close(releaseStart)
		}
	})
	srv := newDaemonServer(state, profiles, true, func(string, ...any) {})
	srv.startInst = func(opts adapter.InstanceOptions) (*adapter.Instance, error) {
		select {
		case <-inStart:
		default:
			close(inStart)
		}
		<-releaseStart
		return &adapter.Instance{Profile: opts.Profile, Port: 41099}, nil
	}
	if err := srv.StartControl(); err != nil {
		t.Fatalf("StartControl: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-releaseStart:
		default:
			close(releaseStart)
		}
		srv.Close()
		<-srv.Done()
	})

	lost := make(chan struct{})
	l := &launcher{
		dir: state, profileDirs: profiles, libexec: libexec, launcherPID: os.Getpid(),
		adapter: adapterState{
			profile:   "a",
			modelHint: "m1",
			lease:     daemonclient.NewDaemonLease(0, "41000", lost, nil),
		},
	}
	routes := l.runner().routes
	ctx, cancel := context.WithCancel(context.Background())
	h := &agentHop{
		run:    filepath.Join(t.TempDir(), "run"),
		stopCh: make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	if err := os.MkdirAll(h.run, 0o700); err != nil {
		t.Fatal(err)
	}
	initial, _ := url.Parse("http://127.0.0.1:41000")
	h.origin.refresh = h.originRefresher(routes, "a", initial)
	h.startOriginWatch(routes)

	close(lost)
	select {
	case <-inStart:
	case <-time.After(3 * time.Second):
		t.Fatal("origin watcher did not reach blocked daemon StartInst")
	}

	stopDone := make(chan struct{})
	go func() {
		h.stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(1 * time.Second):
		t.Fatal("agentHop.stop blocked waiting on in-flight origin AcquireDaemonLease")
	}
}
