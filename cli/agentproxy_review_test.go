package cli

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

// Concurrent requests for one pick race the replacement of an expired, kept
// refusal — the branch that shares or splits the fill — and share it: every
// fill calls `bridge-start`, because the fixture's start fails while its
// fail file stands and a failed start records no bridge for a later fill to
// join, so 20 rounds of 256 callers resolving twice must count 20 lookups,
// one per round, not one per call. The count is read after every round: a
// split fill reddens there even when a later round's unsynchronized map write
// would abort the process first. 512 passes through the cache in a round is
// what makes a split fill happen in practice, not by luck: deleting the h.mu
// pair around h.targets lets rounds split the fill and reddens this count
// without -race (#1185); the gate keeps the race verdict by running this
// under -race (make test-go).
func TestConcurrentResolvesShareTheCacheWithoutARace(t *testing.T) {
	l, h, count := proxyFixture(t, map[string]string{"gw": "type=provider\nprovider=codex\nmodel=m1\n"})
	if err := os.MkdirAll(filepath.Join(l.dir, "auth", "gw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.dir, "bridge-start-fails"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	resolve := h.resolver(l)
	for r := range 20 {
		if r > 0 {
			h.mu.Lock()
			for _, e := range h.targets {
				e.at = time.Now().Add(-2 * failureKept) // expired: the round races the replacement
			}
			h.mu.Unlock()
		}
		var wg sync.WaitGroup
		goNow := make(chan struct{}) // all 256 leave together, into the fill
		for range 256 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-goNow
				for range 2 { // a second pass joins the refusal, never re-starts it
					if _, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1"}); err == nil {
						t.Errorf("the failing bridge start must keep the refusal: round %d", r)
					}
				}
			}()
		}
		close(goNow)
		wg.Wait()
		if b, _ := os.ReadFile(count); strings.Count(string(b), "x") != r+1 {
			t.Fatalf("%d rounds of 256 concurrent resolves share one lookup each: %q", r+1, b)
		}
	}
	if len(h.bridges) != 0 || len(h.adapters) != 0 {
		t.Errorf("a failed start holds no bridge or adapter: %d bridges, %d adapters", len(h.bridges), len(h.adapters))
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
