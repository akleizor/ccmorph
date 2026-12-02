package cli

import (
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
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

// Concurrent callers share one provider fill when replacing an expired
// refusal. Count at bridge acquisition inside this process, without a child
// or a network endpoint. The count checks sharing; make test-go runs this
// under -race to check synchronization as well.
func TestConcurrentResolvesShareTheCacheWithoutARace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gw.conf"), []byte("type=provider\nprovider=codex\nmodel=m1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{dir: dir, profileDirs: filepath.Join(dir, "profiles")}
	h := &agentHop{targets: map[string]*target{}}
	var fills atomic.Int64
	original := acquireBridgeFor
	t.Cleanup(func() { acquireBridgeFor = original })
	acquireBridgeFor = func(_, _, _, _ string, _ io.Writer) (*util.SharedBridge, error) {
		fills.Add(1)
		return nil, util.ErrBridgeNotStarted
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
		var ready, done sync.WaitGroup
		ready.Add(256)
		done.Add(256)
		goNow := make(chan struct{})
		for range 256 {
			go func() {
				defer done.Done()
				ready.Done()
				<-goNow
				for range 2 { // a second pass joins the refusal, never re-starts it
					if _, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1"}); !errors.Is(err, util.ErrBridgeNotStarted) {
						t.Errorf("round %d: got %v, want bridge start refusal", r+1, err)
					}
				}
			}()
		}
		ready.Wait()
		close(goNow)
		done.Wait()
		if got, want := fills.Load(), int64(r+1); got != want {
			t.Fatalf("after round %d: got %d provider fills, want %d (one per round)", r+1, got, want)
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
