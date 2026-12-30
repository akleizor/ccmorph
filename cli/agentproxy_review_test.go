package cli

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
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
	env := l.runner().proxy.agentProxyEnv("p", []string{"CLAUDE_CODE_OAUTH_TOKEN=x"}, true)
	h := l.swapAgents(nil)
	if h == nil {
		t.Fatalf("the proxy did not start: %v", env)
	}
	defer h.stop()
	if v, _ := wire.EnvGet(env, "CLAUDE_CODE_TETHER_LIVE"); v != "0" {
		t.Fatalf("CLAUDE_CODE_TETHER_LIVE = %q, want 0", v)
	}
	if v, _ := wire.EnvGet(env, "HTTPS_PROXY"); v == "" {
		t.Fatalf("a native session is behind the proxy: %v", env)
	}
	h.stop()
	if _, err := os.Stat(h.run); !os.IsNotExist(err) {
		t.Fatalf("run dir stays: %v", err)
	}
	if err := router.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if got := l.runner().proxy.agentProxyEnv("p", []string{"A=b"}, false); len(got) != 1 {
		t.Fatalf("router off changes env: %v", got)
	}
	// With router off, a profile carrying monthly_budget_usd still routes behind the proxy.
	if err := os.WriteFile(state+"/capped.conf", []byte("type=token\ntoken=t\nmonthly_budget_usd=500\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	benv := l.runner().proxy.agentProxyEnv("capped", []string{"CLAUDE_CODE_OAUTH_TOKEN=x"}, false)
	bh := l.swapAgents(nil)
	if bh == nil {
		t.Fatalf("budgeted profile with router off did not start proxy: %v", benv)
	}
	bh.stop()
}

// A signal that stops the helpers while the proxy is still starting finds the
// run dir: it is registered as soon as it exists.
func TestTheRunDirIsRegisteredBeforeTheProxyStarts(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	l := &launcher{dir: state, launcherPID: 4242}
	h, _, err := l.runner().proxy.startAgentHop(agentproxy.Options{}, "")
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

// Concurrent requests for one pick, failing and resolved again, share the
// cache without a data race (run under -race).
func TestConcurrentResolvesShareTheCacheWithoutARace(t *testing.T) {
	l, h, _ := proxyFixture(t, map[string]string{"gw": "type=provider\nprovider=codex\nmodel=m1\n"})
	now := time.Unix(1000, 0)
	resolve := h.targetResolver(l.runtimeEnv(), gatewayd.TargetCacheConfig{Now: func() time.Time { return now }})
	defer h.stop()
	for range 20 {
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resolve(agentproxy.Pick{Word: "gw", Model: "m1"}) // no sign-in: a refusal, kept
			}()
		}
		wg.Wait()
		now = now.Add(2 * gatewayd.FailureKept)

	}
}

// A cached target whose adapter has exited is resolved again, not served to
// fail every later request.
func TestATargetWhoseAdapterDiedIsResolvedAgain(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gw.conf"), []byte("type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, h := &launcher{dir: dir}, &agentHop{}
	defer h.stop()
	dead := false
	resolve := h.targetResolver(l.runtimeEnv(), gatewayd.TargetCacheConfig{
		Gateway: func(_ context.Context, target agentproxy.Target, _ agentproxy.Pick) (agentproxy.Target, func() bool, error) {
			host := "127.0.0.1:1"
			if dead {
				host = "127.0.0.1:2"
			}
			target.Base = &url.URL{Scheme: "http", Host: host}
			return target, func() bool { return dead }, nil
		},
	})
	pick := agentproxy.Pick{Word: "gw", Model: "m1"}
	old, err := resolve(pick)
	if err != nil || old.Base.Host != "127.0.0.1:1" {
		t.Fatalf("initial adapter: %v %v", old.Base, err)
	}
	old.Release()
	dead = true
	tg, err := resolve(pick)
	if err != nil || tg.Base.Host != "127.0.0.1:2" {
		t.Fatalf("did not replace dead adapter: %v %v", tg.Base, err)
	}
	tg.Release()
}

// Different models on one gateway profile share one target and one subagent
// adapter hold, while a strict unconfigured tier is still rejected without
// poisoning valid picks on the same profile.
func TestGatewayPicksShareOneTargetPerProfile(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	conf := filepath.Join(state, "gw.conf")
	if err := os.WriteFile(conf, []byte("type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	install := t.TempDir()
	libexec := filepath.Join(install, "libexec")
	bin := filepath.Join(install, "bin")
	if err := os.MkdirAll(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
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
	defer h.stop()
	resolve := h.resolver(l.runtimeEnv())

	// Strict unconfigured tier fails without poisoning subsequent valid picks.
	if _, err := resolve(agentproxy.Pick{Word: "gw", Model: "opus", Strict: true}); err == nil || !strings.Contains(err.Error(), "no concrete model") {
		t.Fatalf("strict unconfigured tier = %v; want ErrNoConcreteModel", err)
	}

	t1, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1", Strict: true})
	if err != nil {
		t.Fatalf("resolve m1: %v", err)
	}
	defer t1.Release()
	t2, err := resolve(agentproxy.Pick{Word: "gw", Model: "m2", Strict: true})
	if err != nil {
		t.Fatalf("resolve m2: %v", err)
	}
	defer t2.Release()

	if t1.Base.String() != t2.Base.String() {
		t.Fatalf("two models on one profile got different bases: %s vs %s", t1.Base, t2.Base)
	}
	// Strict unconfigured tier still fails even when the profile target is cached.
	if _, err := resolve(agentproxy.Pick{Word: "gw", Model: "opus", Strict: true}); err == nil || !strings.Contains(err.Error(), "no concrete model") {
		t.Fatalf("strict unconfigured tier on cached target = %v; want ErrNoConcreteModel", err)
	}
}
