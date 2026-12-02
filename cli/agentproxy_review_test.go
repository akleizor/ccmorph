package cli

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util"
)

// The proxy turns the tether off for a routed session as the edge path does,
// and its run dir goes with the proxy.
func TestAProxiedSessionTurnsTetherLiveOffAndItsRunDirGoesWithIt(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	if err := router.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: state, launcherPID: os.Getpid()}
	env := l.agentProxyEnv([]string{"CLAUDE_CODE_OAUTH_TOKEN=x"})
	h := l.swapAgents(nil)
	if h == nil {
		t.Fatalf("the proxy did not start: %v", env)
	}
	defer h.stop()
	if v, _ := envGet(env, "CLAUDE_CODE_TETHER_LIVE"); v != "0" {
		t.Fatalf("CLAUDE_CODE_TETHER_LIVE = %q, want 0", v)
	}
	if v, _ := envGet(env, "HTTPS_PROXY"); v == "" {
		t.Fatalf("a native session is behind the proxy: %v", env)
	}
	h.stop()
	if _, err := os.Stat(h.run); !os.IsNotExist(err) {
		t.Fatalf("run dir stays: %v", err)
	}
	if err := router.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if got := l.agentProxyEnv([]string{"A=b"}); len(got) != 1 {
		t.Fatalf("router off changes env: %v", got)
	}
}

// A signal that stops the helpers while the proxy is still starting finds the
// run dir: it is registered as soon as it exists.
func TestTheRunDirIsRegisteredBeforeTheProxyStarts(t *testing.T) {
	state := t.TempDir()
	l := &launcher{dir: state, launcherPID: 4242}
	h, _, err := l.startAgentHop(agentproxy.Options{}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer h.stop()
	if got := l.swapAgents(nil); got != h {
		t.Fatalf("registered hop = %v, want %v", got, h)
	}
	l.swapAgents(h)
	l.stopHelpers()
	if _, err := os.Stat(h.run); !os.IsNotExist(err) {
		t.Fatalf("stopHelpers leaves the run dir: %v", err)
	}
}

// Concurrent requests for one pick, with the cache emptied between rounds,
// share the fill: the fixture's bridge-start seam counts every resolve this
// process runs, so 20 rounds of 8 must write 20 lines, not one per call.
// The gate keeps the race verdict by running this under -race (make test-go).
func TestConcurrentResolvesShareTheCacheWithoutARace(t *testing.T) {
	l, h, count := proxyFixture(t, map[string]string{"gw": "type=provider\nprovider=codex\nmodel=m1\n"})
	if err := os.MkdirAll(filepath.Join(l.dir, "auth", "gw"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolve := h.resolver(l)
	spinners := 0                  // two resolvers never yield at the door, so two enter the
	if runtime.GOMAXPROCS(0) > 1 { // fill truly together; the rest make room
		spinners = 2
	}
	for range 20 {
		var wg sync.WaitGroup
		var arrived atomic.Int64
		for i := range 8 {
			wg.Add(1)
			go func(spins bool) {
				defer wg.Done()
				arrived.Add(1)
				if spins {
					for arrived.Load() < 8 {
					}
				} else {
					for arrived.Load() < 8 {
						runtime.Gosched()
					}
				}
				if _, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1"}); err != nil {
					t.Errorf("the fixture's bridge starts for this pick: %v", err)
				}
			}(i < spinners)
		}
		wg.Wait()
		h.mu.Lock()
		h.targets = map[string]*target{} // emptied: the next round's eight race the fill
		h.mu.Unlock()
	}
	// One lookup per round, not one per call. Deleting the h.mu pair around
	// h.targets lets several goroutines of a round see the empty slot and
	// fill it separately; not recording the fill makes every call resolve —
	// either way this count reddens without -race (#1185).
	if b, _ := os.ReadFile(count); strings.Count(string(b), "x") != 20 {
		t.Fatalf("20 rounds of 8 concurrent resolves share one lookup each: %q", b)
	}
}

// A cached target whose adapter has exited is resolved again, not served to
// fail every later request.
func TestATargetWhoseAdapterDiedIsResolvedAgain(t *testing.T) {
	l, h, _ := proxyFixture(t, map[string]string{"gw": "type=provider\nprovider=codex\nmodel=m1\n"})
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	id := "gw\x00m1"
	stale := &target{t: agentproxy.Target{Base: &url.URL{Scheme: "http", Host: "127.0.0.1:1"}}, sa: &util.SharedAdapter{PID: dead.Process.Pid}}
	stale.once.Do(func() {})
	h.targets[id] = stale
	tg, err := h.resolver(l)(agentproxy.Pick{Word: "gw", Model: "m1"})
	if err == nil || tg.Base != nil {
		t.Fatalf("the dead adapter's target was served: %+v %v", tg, err)
	}
}
