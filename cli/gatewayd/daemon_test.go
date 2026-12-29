package gatewayd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

const testCoreVersion = "0.6.72-test"

var testStateRoot string

func TestMain(m *testing.M) {
	// Control health checks probe os.Executable() for a core version. The test
	// binary has no core release to report; don't start a nested test suite.
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		os.Exit(2)
	}
	if lib, err := filepath.Abs("../../lib"); err == nil {
		os.Setenv("CCMORPH_LIB_DIR", lib)
	}
	// Re-executed race binaries need not sleep before exiting.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
	// Re-exec helpers receive their state paths from the parent test.
	// Dispatch before allocating a suite root they cannot clean up on exit.
	if os.Getenv("CCMORPH_TEST_DAEMON_HELPER") == "1" {
		os.Exit(runDaemonTestHelper())
	}
	if mode := os.Getenv("CCMORPH_SERVE_SIG_HELPER"); mode != "" {
		os.Exit(runServeSignalTestHelper(mode))
	}
	root, err := os.MkdirTemp("", "ccmorph-gatewayd-state-")
	if err != nil {
		panic(err)
	}
	testStateRoot = root
	os.Setenv("XDG_STATE_HOME", root)
	rc := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(rc)
}

func writeGatewayConf(t *testing.T, state, name, body string) string {
	t.Helper()
	p := filepath.Join(state, name+".conf")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDaemonSharesInstanceAcrossLeasesAndTracksOnlySessions(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	var starts atomic.Int32
	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		starts.Add(1)
		return &adapter.Instance{Profile: o.Profile, Port: 41234}, nil
	}})
	ds.pool.idleProfile = 50 * time.Millisecond
	if err := ds.StartControl(); err != nil {
		t.Fatalf("StartControl: %v", err)
	}
	defer ds.Close()

	l1, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 11111, io.Discard)
	if !ok || l1.Port != "41234" {
		t.Fatalf("session lease failed: ok=%v port=%q", ok, l1.Port)
	}
	l2, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m2", "subagent", 22222, io.Discard)
	if !ok || l2.Port != "41234" {
		t.Fatalf("subagent lease failed: ok=%v port=%q", ok, l2.Port)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("startInst called %d times, want 1 shared instance", got)
	}

	if prof := daemonclient.DaemonSessionProfile(state, 11111); prof != "gw" {
		t.Fatalf("session 11111 profile = %q, want gw", prof)
	}
	if prof := daemonclient.DaemonSessionProfile(state, 22222); prof != "" {
		t.Fatalf("subagent 22222 must not appear in sessions map, got %q", prof)
	}

	l1.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && daemonclient.DaemonSessionProfile(state, 11111) != "" {
		time.Sleep(15 * time.Millisecond)
	}
	if prof := daemonclient.DaemonSessionProfile(state, 11111); prof != "" {
		t.Fatalf("closed session lease still reported: %q", prof)
	}
	l2.Close()

	// After idleProfile elapses with zero leases, the profile entry is evicted.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h, err := daemonclient.ProbeDaemonHealth(ds.control.sockPath)
		if err == nil && len(h.Profiles) == 0 && h.Leases == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h, _ := daemonclient.ProbeDaemonHealth(ds.control.sockPath)
	t.Fatalf("expected idle profile eviction, still have health=%+v", h)
}

func TestDaemonConfChangeStartsFreshInstanceAndDrainsOld(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	conf := writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k1\n")

	var nextPort atomic.Int32
	nextPort.Store(42000)
	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		p := int(nextPort.Add(1))
		return &adapter.Instance{Profile: o.Profile, Port: p}, nil
	}})
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	l1, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 101, io.Discard)
	if !ok || l1.Port != "42001" {
		t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
	}
	defer l1.Close()

	// Rotate the profile conf and bump mtime so ConfStamp changes.
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k2-rotated\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(conf, future, future)

	l2, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 102, io.Discard)
	if !ok || l2.Port != "42002" {
		t.Fatalf("l2 after conf change = ok:%v port:%q, want 42002", ok, l2.Port)
	}
	defer l2.Close()
}

func TestDaemonDrainHandsOverSocketWhileKeepingActiveLease(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	ds1 := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 43001}, nil
	}})
	ds1.control.idleDaemon = 0
	if err := ds1.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds1.Close()

	l1, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 301, io.Discard)
	if !ok || l1.Port != "43001" {
		t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
	}

	if err := daemonclient.SendDaemonDrain(ds1.control.sockPath); err != nil {
		t.Fatalf("SendDaemonDrain: %v", err)
	}
	select {
	case <-ds1.Done():
		t.Fatal("ds1 exited while l1 was still active")
	case <-time.After(60 * time.Millisecond):
	}

	ds2 := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 43002}, nil
	}})
	ds2.control.idleDaemon = 0
	if err := ds2.StartControl(); err != nil {
		t.Fatalf("ds2 StartControl: %v", err)
	}
	defer ds2.Close()

	l2, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 302, io.Discard)
	if !ok || l2.Port != "43002" {
		t.Fatalf("l2 on ds2 = ok:%v port:%q, want 43002", ok, l2.Port)
	}
	defer l2.Close()

	l1.Close()
	select {
	case <-ds1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("ds1 did not exit after its last lease closed")
	}
	if _, err := daemonclient.ProbeDaemonHealth(ds2.control.sockPath); err != nil {
		t.Fatalf("ds1 shutdown broke ds2 socket: %v", err)
	}
}

func TestDaemonHandoverDoesNotUnlinkReplacementSocket(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"drain", "close"} {
		t.Run(action, func(t *testing.T) {
			state := t.TempDir()
			profiles := filepath.Join(state, "profiles")
			if err := os.MkdirAll(profiles, 0o700); err != nil {
				t.Fatal(err)
			}
			writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

			ds1 := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
				return &adapter.Instance{Profile: o.Profile, Port: 43001}, nil
			}})
			ds1.control.idleDaemon = 0
			if err := ds1.StartControl(); err != nil {
				t.Fatal(err)
			}
			defer ds1.Close()

			var l1 *daemonclient.DaemonLease
			if action == "drain" {
				var ok bool
				l1, ok = daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 301, io.Discard)
				if !ok || l1.Port != "43001" {
					t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
				}
				defer l1.Close()
			}

			if err := os.Remove(ds1.control.sockPath); err != nil {
				t.Fatal(err)
			}

			ds2 := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
				return &adapter.Instance{Profile: o.Profile, Port: 43002}, nil
			}})
			ds2.control.idleDaemon = 0
			if err := ds2.StartControl(); err != nil {
				t.Fatalf("ds2 StartControl: %v", err)
			}
			defer ds2.Close()

			if action == "drain" {
				ds1.Drain()
			} else {
				ds1.Close()
			}

			if _, err := os.Stat(ds2.control.sockPath); err != nil {
				t.Fatalf("old daemon %s removed replacement socket: %v", action, err)
			}
			if _, err := daemonclient.ProbeDaemonHealth(ds2.control.sockPath); err != nil {
				t.Fatalf("replacement daemon unhealthy after old %s: %v", action, err)
			}
			l2, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 302, io.Discard)
			if !ok || l2.Port != "43002" {
				t.Fatalf("l2 on ds2 after old %s = ok:%v port:%q, want 43002", action, ok, l2.Port)
			}
			l2.Close()

			if l1 != nil {
				l1.Close()
				select {
				case <-ds1.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("ds1 did not exit after its last lease closed")
				}
				if _, err := daemonclient.ProbeDaemonHealth(ds2.control.sockPath); err != nil {
					t.Fatalf("ds1 shutdown after handover broke ds2 socket: %v", err)
				}
			}
		})
	}
}

func TestDaemonAutoIdleExitsWhenZeroLeases(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 44001}, nil
	}})
	ds.control.idleDaemon = 200 * time.Millisecond
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	lease, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 401, io.Discard)
	if !ok {
		t.Fatal("AcquireDaemonLease failed")
	}
	lease.Close()

	select {
	case <-ds.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("auto-spawned daemon did not exit after idle timeout")
	}
}

func TestServeGatewayRoutesTranslatedProfileInProcessAndExposesDaemonSocket(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"demo-chat","object":"model","supported_endpoints":["/v1/chat/completions"]}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"demo-chat","choices":[{"index":0,"message":{"role":"assistant","content":"served in-process"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":3}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url="+upstream.URL+"\napi_key=sk-gw\nmodel=demo-chat\n")

	tokFile := filepath.Join(t.TempDir(), "serve.token")
	_ = os.WriteFile(tokFile, []byte("gw-secret\n"), 0o600)

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- ServeIO(state, profiles, filepath.Join(t.TempDir(), "ccmorph-core"), testCoreVersion, []string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
		pw.Close()
	}()
	defer func() {
		close(stopCh)
		<-done
	}()

	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY: %v stderr=%q", err, stderr.String())
	}
	_, addr, _ := strings.Cut(strings.TrimSpace(readyLine), "addr=")

	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/p/gw/v1/messages",
		strings.NewReader(`{"model":"demo-chat","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("gateway POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "served in-process") {
		t.Fatalf("gateway status=%d body=%s stderr=%s", resp.StatusCode, string(body), stderr.String())
	}

	h, err := daemonclient.ProbeDaemonHealth(daemonclient.DaemonSocketPath(state))
	if err != nil {
		t.Fatalf("ProbeDaemonHealth: %v", err)
	}
	if !h.Supervised || h.PID != os.Getpid() {
		t.Fatalf("unexpected daemon health: %+v", h)
	}
}

func TestGatewayResolverCachesConfMetaPerStamp(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	confPath := writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://api.anthropic.com\n"+"api_"+"key=k1\nmodel=claude-sonnet-5-5\n")

	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true})
	defer ds.Close()
	resolve := ds.routes.Resolve

	t1, err := resolve(agentproxy.Pick{Word: "gw"})
	if err != nil || t1.Key != "k1" || t1.DefaultModel != "claude-sonnet-5-5" {
		t.Fatalf("first resolve = (%+v, %v)", t1, err)
	}
	defer t1.Release()
	ds.routes.mu.Lock()
	firstMeta := ds.routes.confMeta["gw"]
	ds.routes.mu.Unlock()
	if firstMeta == nil {
		t.Fatal("expected confMeta cache entry after first resolve")
	}

	t2, err := resolve(agentproxy.Pick{Word: "gw"})
	if err != nil || t2.Key != "k1" {
		t.Fatalf("second resolve = (%+v, %v)", t2, err)
	}
	defer t2.Release()
	ds.routes.mu.Lock()
	secondMeta := ds.routes.confMeta["gw"]
	ds.routes.mu.Unlock()
	if secondMeta != firstMeta {
		t.Fatal("expected identical cached confMeta pointer when conf stamp is unchanged")
	}

	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://api.anthropic.com\n"+"api_"+"key=k2-longer\nmodel=claude-opus-5-5\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(confPath, future, future)

	t3, err := resolve(agentproxy.Pick{Word: "gw"})
	if err != nil || t3.Key != "k2-longer" || t3.DefaultModel != "claude-opus-5-5" {
		t.Fatalf("refreshed resolve = (%+v, %v)", t3, err)
	}
	defer t3.Release()
	ds.routes.mu.Lock()
	thirdMeta := ds.routes.confMeta["gw"]
	ds.routes.mu.Unlock()
	if thirdMeta == firstMeta {
		t.Fatal("expected confMeta to refresh after conf stamp change")
	}
}

func TestProfileCacheEvictionOnStatErrorAudit36R4(t *testing.T) {
	t.Parallel()
	const name = "gw"
	state := t.TempDir()
	valid := "type=apikey\nbase_url=https://gw.test\napi_key=k\nmodel=demo\n"
	conf := writeGatewayConf(t, state, name, valid)
	ds := NewServer(ServerConfig{StateDir: state, Supervised: true, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 41234}, nil
	}})
	t.Cleanup(ds.Close)
	ds.pool.idleProfile = 0
	ds.routes.cfg.CacheGateway = true
	pick := agentproxy.Pick{Word: name}
	resolve := func() error {
		target, err := ds.resolveTarget(pick)
		if err == nil {
			target.Release()
		}
		return err
	}
	acquire := func() error {
		id, _, err := ds.AcquireProfile(t.Context(), name, "demo", daemonclient.RoleSubagent, 0)
		if err == nil {
			ds.ReleaseLease(id)
		}
		return err
	}
	cached := func() (*adapter.Instance, *cachedTarget, *CachedConfMeta) {
		ds.mu.Lock()
		var inst *adapter.Instance
		if dp := ds.pool.profiles[name]; dp != nil {
			inst = dp.inst
		}
		ds.mu.Unlock()
		ds.routes.mu.Lock()
		defer ds.routes.mu.Unlock()
		return inst, ds.routes.entries[name], ds.routes.confMeta[name]
	}
	warm := func(t *testing.T) (*adapter.Instance, *cachedTarget, *CachedConfMeta) {
		t.Helper()
		if err := resolve(); err != nil {
			t.Fatal(err)
		}
		inst, entry, meta := cached()
		if !inst.Alive() || entry == nil || meta == nil {
			t.Fatal("first resolve did not cache a live adapter, target, and metadata")
		}
		return inst, entry, meta
	}
	inst, entry, meta := warm(t)

	t.Run("permission denied", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can stat entries in a directory without search permission")
		}
		restore := func() {
			if err := os.Chmod(state, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(restore)
		if err := os.Chmod(state, 0); err != nil {
			t.Fatal(err)
		}
		if err := resolve(); !errors.Is(err, os.ErrPermission) {
			t.Errorf("resolve with inaccessible config: %v, want permission error", err)
		}
		if gotInst, gotEntry, gotMeta := cached(); gotInst != inst || gotEntry != entry || gotMeta != meta || !inst.Alive() {
			t.Error("failed resolve changed the cached adapter, target, or metadata")
		}
		if err := acquire(); !errors.Is(err, os.ErrPermission) {
			t.Errorf("acquire with inaccessible config: %v, want permission error", err)
		}
		if gotInst, gotEntry, gotMeta := cached(); gotInst != inst || gotEntry != entry || gotMeta != meta || !inst.Alive() {
			t.Error("failed acquire changed the cached adapter, target, or metadata")
		}
		restore()
		if err := resolve(); err != nil {
			t.Fatal(err)
		}
		if gotInst, gotEntry, gotMeta := cached(); gotInst != inst || gotEntry != entry || gotMeta != meta || !inst.Alive() {
			t.Error("resolve after permission recovery did not reuse the original adapter, target, and metadata")
		}
	})

	t.Run("missing config", func(t *testing.T) {
		inst, _, _ := cached()
		if err := os.Remove(conf); err != nil {
			t.Fatal(err)
		}
		if err := resolve(); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("resolve with missing config: %v, want not-exist error", err)
		}
		if _, gotEntry, gotMeta := cached(); gotEntry != nil || gotMeta != nil {
			t.Error("missing config left the target or metadata cached")
		}
		if err := acquire(); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("acquire with missing config: %v, want not-exist error", err)
		}
		if gotInst, _, _ := cached(); gotInst != nil || inst.Alive() {
			t.Error("missing config left the adapter cached or alive")
		}
	})

	t.Run("invalid edit Audit37F1", func(t *testing.T) {
		writeGatewayConf(t, state, name, valid)
		inst, entry, _ := warm(t)
		if err := os.WriteFile(conf, []byte("type=bogus\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := resolve(); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("resolve with invalid config: %v, want a validation error", err)
		}
		if gotInst, gotEntry, gotMeta := cached(); gotInst != nil || gotEntry != nil || gotMeta != nil {
			t.Error("invalid config left the adapter, target, or metadata cached")
		}
		if !entry.released || inst.Alive() {
			t.Error("invalid config did not release the target and close its adapter")
		}
	})
}

func TestTargetCacheCloseWithContendedBridgeMutexAudit21(t *testing.T) {
	state := t.TempDir()
	cache := NewTargetCache(TargetCacheConfig{StateDir: state})
	d := util.SharedDaemon{State: filepath.Join(state, ".provider.bridge")}
	peer, users, _, err := d.Acquire(t.Context(), false)
	if peer != nil {
		defer peer.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	d.Users = users
	t.Cleanup(func() { _ = users.Close() })
	cache.entries["provider"] = &cachedTarget{bridge: heldBridge{b: &bridge.SharedBridge{SharedDaemon: d}}}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.closeWithBudget(200 * time.Millisecond)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		_ = peer.Close()
		<-done
		t.Fatal("cache close did not return while the peer held the bridge mutex")
	}
	// Close may return at the deadline before the release observes cancellation.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for util.OthersHold(d.UsersPath()) {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("bridge users lock was not released while the peer held the mutex")
		}
	}
}

func TestTargetCacheCloseJoinsLateReleaseAudit22(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			state := t.TempDir()
			writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\n"+"api_"+"key=k\n")
			synctest.Test(t, func(t *testing.T) {
				releasing, finish, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
				idleRelease := make(chan struct{})
				cache := NewTargetCache(TargetCacheConfig{
					StateDir: state, CacheGateway: cached,
					Gateway: func(_ context.Context, target agentproxy.Target, _ agentproxy.Pick) (agentproxy.Target, func() bool, error) {
						target.Release = func() {
							close(releasing)
							<-finish
						}
						return target, nil, nil
					},
				})
				target, err := cache.Resolve(agentproxy.Pick{Word: "gw"})
				if err != nil {
					t.Fatal(err)
				}
				defer cache.Close()
				defer target.Release()
				unblock := sync.OnceFunc(func() { close(finish) })
				defer unblock()
				// Keep Close in its initial backend drain while the borrower starts
				// releasing after admission is sealed.
				cache.entries["idle"] = &cachedTarget{t: agentproxy.Target{Release: func() { <-idleRelease }}}
				finishIdle := sync.OnceFunc(func() { close(idleRelease) })
				defer finishIdle()
				go func() {
					cache.Close()
					close(closed)
				}()
				<-cache.ctx.Done()                 // Admissions are sealed.
				time.Sleep(150 * time.Millisecond) // Fake time, not a wall-clock wait.
				go target.Release()
				<-releasing
				finishIdle()
				synctest.Wait()
				select {
				case <-closed:
					t.Fatal("Close returned before the late release finished")
				default:
				}
				unblock()
				synctest.Wait()
				select {
				case <-closed:
				default:
					t.Fatal("Close did not return after the late release finished")
				}
			})
		})
	}
}

func TestBlockedProfileKeychainDoesNotDelayAnotherProfile(t *testing.T) {
	state, bin := t.TempDir(), t.TempDir()
	started := filepath.Join(bin, "started")
	t.Setenv("PATH", bin)
	t.Setenv("SECURITY_STARTED", started)
	script := `#!/bin/sh
if [ ! -e "$SECURITY_STARTED" ]; then
    : > "$SECURITY_STARTED"
    /bin/sleep 2
fi
printf 'slow-key\n'
`
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	writeGatewayConf(t, state, "slow", "type=apikey\n"+"api_"+"key=keychain:slow\n")
	writeGatewayConf(t, state, "fast", "type=apikey\n"+"api_"+"key=fast-key\n")
	cache := NewTargetCache(TargetCacheConfig{StateDir: state})
	defer cache.Close()
	resolve := func(name, want string) error {
		target, err := cache.Resolve(agentproxy.Pick{Word: name})
		if err != nil {
			return err
		}
		defer target.Release()
		if target.Key != want {
			return fmt.Errorf("profile %s resolved with the wrong key", name)
		}
		return nil
	}
	slow := make(chan error, 1)
	go func() { slow <- resolve("slow", "slow-key") }()
	defer func() {
		if err := <-slow; err != nil {
			t.Error(err)
		}
	}()
	waitForSecurityStart(t, started)

	fast := make(chan error, 1)
	go func() { fast <- resolve("fast", "fast-key") }()
	select {
	case err := <-fast:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("unrelated profile did not resolve within 300ms while security was blocked")
		<-fast
	}
}

func waitForSecurityStart(t *testing.T, started string) {
	t.Helper()
	deadline := time.After(time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(started); err == nil {
			return
		}
		select {
		case <-deadline:
			t.Fatal("fake security did not start")
		case <-ticker.C:
		}
	}
}

func TestDaemonAcquireProfileRetriesDifferentModelAfterFailure(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.example\n"+"api_"+"key=k1\n")

	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true, StartInst: func(_ context.Context, opts adapter.InstanceOptions) (*adapter.Instance, error) {
		if opts.Model == "bad-model" {
			return nil, errors.New("model 'bad-model' is unusable")
		}
		return &adapter.Instance{Port: 43210}, nil
	}})
	defer ds.Close()

	if _, _, err := ds.AcquireProfile(t.Context(), "gw", "bad-model", "session", 1); err == nil {
		t.Fatal("expected bad-model acquire to fail")
	}
	id, port, err := ds.AcquireProfile(t.Context(), "gw", "good-model", "session", 2)
	if err != nil || port != "43210" {
		t.Fatalf("good-model retry = (%d, %q, %v), want port 43210", id, port, err)
	}
	ds.ReleaseLease(id)
}

func TestDaemonSharedStartCancellation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cancelFollower bool
	}{
		{name: "healthy follower"},
		{name: "both callers cancel", cancelFollower: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			writeGatewayConf(t, state, "gw", "type=apikey\n")
			synctest.Test(t, func(t *testing.T) {
				testSharedStartCancellation(t, state, tc.cancelFollower)
			})
		})
	}
}

func testSharedStartCancellation(t *testing.T, state string, cancelFollower bool) {
	t.Helper()
	const port = 43210
	ready := make(chan struct{})
	started := make(chan struct{}, 2)
	stopped := make(chan error, 2)
	d := NewServer(ServerConfig{StateDir: state, Supervised: true, StartInst: func(ctx context.Context, _ adapter.InstanceOptions) (*adapter.Instance, error) {
		started <- struct{}{}
		select {
		case <-ready:
			stopped <- nil
			return &adapter.Instance{Port: port}, nil
		case <-ctx.Done():
			stopped <- ctx.Err()
			return nil, ctx.Err()
		}
	}})
	defer d.Close()

	acquire := func() (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			id, gotPort, err := d.AcquireProfile(ctx, "gw", "model", daemonclient.RoleSession, 0)
			if err == nil {
				d.ReleaseLease(id)
				if id == 0 || gotPort != strconv.Itoa(port) {
					err = fmt.Errorf("unexpected lease %d on port %q", id, gotPort)
				}
			}
			result <- err
		}()
		return cancel, result
	}
	cancelLeader, leader := acquire()
	defer cancelLeader()
	<-started
	cancelNext, follower := acquire()
	defer cancelNext()
	synctest.Wait() // Both callers are now waiting on the same startup.
	cancelLeader()
	synctest.Wait()
	checkSharedStartResult(t, leader, context.Canceled)
	select {
	case err := <-stopped:
		t.Fatalf("startup finished while the follower was still waiting: %v", err)
	default:
	}
	if cancelFollower {
		cancelNext()
		synctest.Wait()
		checkSharedStartResult(t, follower, context.Canceled)
		checkSharedStartResult(t, stopped, context.Canceled)
		return
	}
	close(ready)
	synctest.Wait()
	checkSharedStartResult(t, follower, nil)
	select {
	case <-started:
		t.Fatal("follower started a second adapter instead of sharing the first")
	default:
	}
}

func TestDaemonCloseJoinsCanceledProfileStartAudit20(t *testing.T) {
	state := t.TempDir()
	writeGatewayConf(t, state, "gw", "type=apikey\n")
	synctest.Test(t, func(t *testing.T) {
		started, finish := make(chan struct{}), make(chan struct{})
		allowFinish := sync.OnceFunc(func() { close(finish) })
		defer allowFinish()
		d := NewServer(ServerConfig{StateDir: state, Supervised: true, StartInst: func(ctx context.Context, _ adapter.InstanceOptions) (*adapter.Instance, error) {
			close(started)
			<-ctx.Done()
			<-finish
			return nil, ctx.Err()
		}})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, _, err := d.AcquireProfile(ctx, "gw", "model", daemonclient.RoleSession, 0)
			result <- err
		}()
		<-started
		cancel()
		synctest.Wait()
		checkSharedStartResult(t, result, context.Canceled)

		closed := make(chan struct{})
		go func() { d.Close(); close(closed) }()
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("Close returned before the canceled profile start exited")
		default:
		}
		allowFinish()
		<-closed
	})
}

func checkSharedStartResult(t *testing.T, result <-chan error, want error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("result = %v, want %v", err, want)
		}
	default:
		t.Fatalf("no result, want %v", want)
	}
}

func usageRowPath(root, needle string) (string, bool) {
	usage := filepath.Join(root, "usage")
	found := ""
	_ = filepath.WalkDir(usage, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if data, err := os.ReadFile(p); err == nil && strings.Contains(string(data), needle) {
			found = p
		}
		return nil
	})
	return found, found != ""
}

func TestDaemonTurnKeepsUsageRowsOutOfHomeState(t *testing.T) {
	if got, want := paths.StateDir(), filepath.Join(testStateRoot, "ccmorph"); got != want {
		t.Fatalf("GH-2181: StateDir()=%s, TestMain pinned %s", got, want)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gh2181-chat","object":"model","supported_endpoints":["/v1/chat/completions"]}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"gh2181-cli-row","object":"chat.completion","model":"gh2181-chat","choices":[{"index":0,"message":{"role":"assistant","content":"served"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":3}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url="+upstream.URL+"\napi_"+"key=sk-gw\nmodel=demo-chat\n")

	tokFile := filepath.Join(t.TempDir(), "serve.token")
	_ = os.WriteFile(tokFile, []byte("gw-secret\n"), 0o600)

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- ServeIO(state, profiles, filepath.Join(t.TempDir(), "ccmorph-core"), testCoreVersion, []string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
		pw.Close()
	}()
	defer func() {
		close(stopCh)
		<-done
	}()

	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY: %v stderr=%q", err, stderr.String())
	}
	_, addr, _ := strings.Cut(strings.TrimSpace(readyLine), "addr=")

	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/p/gw/v1/messages",
		strings.NewReader(`{"model":"gh2181-chat","max_tokens":32,"messages":[{"role":"user","content":"gh2181"}]}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("gateway POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gateway status=%d body=%s stderr=%s", resp.StatusCode, string(body), stderr.String())
	}

	root := paths.StateDir()
	deadline := time.Now().Add(5 * time.Second)
	rowPath := ""
	for time.Now().Before(deadline) {
		if p, ok := usageRowPath(root, `"gh2181-cli-row"`); ok {
			rowPath = p
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rowPath == "" {
		t.Fatalf("the served turn's usage row never landed under the pinned state root %s", root)
	}
	if data, _ := os.ReadFile(rowPath); !strings.Contains(string(data), `"profile":"gw"`) {
		t.Fatalf("row %s is not this fixture's gw row: %s", rowPath, data)
	}
	fallback := filepath.Join(home, ".local", "state", "ccmorph")
	if _, err := os.Stat(fallback); !os.IsNotExist(err) {
		t.Fatalf("GH-2181: the turn wrote into the $HOME fallback ledger %s (err=%v)", fallback, err)
	}
}

func TestDaemonHealthReportsBinaryIdentityAndOutdated(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)

	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, CoreVersion: testCoreVersion})
	defer ds.Close()

	health := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		controlAPI{ds}.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("health body is not json: %v (%s)", err, rec.Body.String())
		}
		return body
	}

	body := health()
	if got, _ := body["binary"].(string); got != bridge.CurrentCoreIdentity(testCoreVersion) {
		t.Fatalf("health binary = %q, want current core identity %q", got, bridge.CurrentCoreIdentity(testCoreVersion))
	}
	if got, _ := body["version"].(string); got != testCoreVersion {
		t.Fatalf("health version = %q, want %q", got, testCoreVersion)
	}
	if got, ok := body["outdated"].(bool); !ok || got {
		t.Fatalf("an unreplaced daemon binary must answer outdated false, got %v", body["outdated"])
	}

	olderStart := strconv.FormatInt(time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC).UnixNano(), 10)
	diskPath := filepath.Join(state, "core")
	probes := 0
	diskStamp := time.Date(2021, time.January, 1, 0, 0, 0, 0, time.UTC)
	setDaemon := func(id string, diskRelease string) {
		t.Helper()
		if err := os.WriteFile(diskPath, []byte(diskRelease), 0o600); err != nil {
			t.Fatal(err)
		}
		diskStamp = diskStamp.Add(time.Second)
		if err := os.Chtimes(diskPath, diskStamp, diskStamp); err != nil {
			t.Fatal(err)
		}
		ds.mu.Lock()
		ds.control.binPath = diskPath
		ds.control.binID = id
		ds.control.versionProbe = func(string) string { probes++; return diskRelease }
		ds.mu.Unlock()
	}

	setDaemon("0.6.73|"+olderStart+"|cafe2468", "0.6.74")
	body = health()
	if got, ok := body["outdated"].(bool); !ok || !got {
		t.Fatalf("newer release on disk must answer outdated true, got %v", body["outdated"])
	}

	if repeat := health(); repeat["outdated"] != true || probes != 1 {
		t.Fatalf("unchanged health = %v, probes = %d; want outdated true and one probe", repeat, probes)
	}

	setDaemon("0.6.73|"+olderStart+"|cafe2468", "0.6.72")
	body = health()
	if got, ok := body["outdated"].(bool); !ok || got {
		t.Fatalf("older release on disk must answer outdated false, got %v", body["outdated"])
	}

	if probes != 2 {
		t.Fatalf("updated file probes = %d, want 2", probes)
	}

	setDaemon("0.6.73|"+olderStart+"|cafe2468", "0.6.73")
	body = health()
	if got, ok := body["outdated"].(bool); !ok || !got {
		t.Fatalf("same-release rebuild written after start must answer outdated true, got %v", body["outdated"])
	}
}

func TestDaemonHealthRetriesFailedVersionProbe(t *testing.T) {
	buildTime := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name, first, version string
		mtime                time.Time
		want                 bool
	}{
		{"older-mtime-upgrade", "", "0.6.73", buildTime.Add(-time.Hour), true},
		{"newer-mtime-downgrade", "not a release", "0.6.71", buildTime.Add(time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := NewServer(ServerConfig{StateDir: t.TempDir()})
			t.Cleanup(ds.Close)
			ds.control.binPath = filepath.Join(ds.stateDir, "core")
			if err := os.WriteFile(ds.control.binPath, []byte("stub"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(ds.control.binPath, tc.mtime, tc.mtime); err != nil {
				t.Fatal(err)
			}
			ds.control.binID = fmt.Sprintf("0.6.72|%d|running", buildTime.UnixNano())
			version := tc.first
			ds.control.versionProbe = func(string) string { return version }
			health := func() bool {
				t.Helper()
				w := httptest.NewRecorder()
				controlAPI{ds}.handleHealth(w, httptest.NewRequest(http.MethodGet, "/health", nil))
				var got daemonclient.DaemonHealth
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				return got.Outdated
			}
			if got := health(); got == tc.want {
				t.Fatalf("failed probe did not use mtime fallback: outdated=%t", got)
			}
			version = tc.version
			if got := health(); got != tc.want {
				t.Fatalf("successful re-probe: outdated=%t, want %t", got, tc.want)
			}
		})
	}
}

func TestDaemonHealthAndStartControlWithHungVersionProbe(t *testing.T) {
	const responseBudget = 1500 * time.Millisecond
	state := t.TempDir()
	owner := NewServer(ServerConfig{StateDir: state, Supervised: true})
	owner.control.binPath = writeGatewayConf(t, state, "core", "stub")
	blocked := make(chan struct{})
	var probes atomic.Int32
	owner.control.versionProbe = func(string) string {
		probes.Add(1)
		<-blocked
		return ""
	}
	t.Cleanup(owner.Close)
	t.Cleanup(func() { close(blocked) })
	if err := owner.StartControl(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	h, err := daemonclient.ProbeDaemonHealth(owner.control.sockPath)
	if err != nil || !h.Supervised || time.Since(start) >= responseBudget {
		t.Fatalf("/health after %s = %+v, %v; want 200 before %s", time.Since(start), h, err, responseBudget)
	}
	newcomer := NewServer(ServerConfig{StateDir: state, Supervised: true})
	t.Cleanup(newcomer.Close)
	if err := newcomer.StartControl(); err != nil {
		t.Fatalf("StartControl could not recognize the live owner: %v", err)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("health calls started %d probes for the same hung executable; want one", got)
	}
}

func TestDaemonDrainKeepsRoutedTokenStream(t *testing.T) {
	const first, last = "first\n", "last\n"
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		<-finish
		_, _ = io.WriteString(w, last)
	}))
	defer upstream.Close()

	state := t.TempDir()
	writeGatewayConf(t, state, "tok", "type=token\ntoken=test-token\n")
	base, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	ds := NewServer(ServerConfig{StateDir: state, AnthropicBase: base, Supervised: true})
	defer ds.Close()
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	gw, err := agentproxy.StartGateway(agentproxy.GatewayOptions{
		Listen: "127.0.0.1:0", AllowUnauthenticated: true, Resolve: ds.resolveTarget,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	defer release()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + gw.Addr() + "/p/tok/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	part := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, part); err != nil || string(part) != first || resp.StatusCode != http.StatusOK {
		t.Fatalf("stream start = %d %q, %v", resp.StatusCode, part, err)
	}
	h, err := daemonclient.ProbeDaemonHealth(ds.control.sockPath)
	if err != nil || h.Leases != 0 {
		t.Fatalf("health = %+v, %v; want no adapter leases", h, err)
	}
	if err := daemonclient.SendDaemonDrain(ds.control.sockPath); err != nil {
		t.Fatal(err)
	}
	daemonclient.WaitSocketGone(ds.control.sockPath, time.Second)
	// Take the same lock as Drain so the check cannot beat its decision
	// to shut down after it unlinks the socket.
	ds.mu.Lock()
	draining, closed := ds.control.draining, ds.control.closed
	ds.mu.Unlock()
	if !draining || closed {
		t.Fatalf("active stream: draining=%t, closing=%t; want draining without closing", draining, closed)
	}

	release()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != last {
		t.Fatalf("stream tail = %q, %v; want %q", body, err, last)
	}
	select {
	case <-ds.Done():
	case <-time.After(time.Second):
		t.Fatal("daemon did not exit after the final routed stream completed")
	}
}

func runDaemonTestHelper() int {
	var args []string
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 || args[0] != "daemon" {
		return 2
	}
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "")
	profileDirs := fs.String("profile-dirs", "", "")
	_ = fs.Parse(args[1:])

	ds := NewServer(ServerConfig{StateDir: *stateDir, ProfileDirs: *profileDirs, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 44302}, nil
	}})
	if id := os.Getenv("CCMORPH_TEST_DAEMON_BIN_ID"); id != "" {
		ds.control.binID = id
	}
	ds.control.idleDaemon = 5 * time.Second
	if err := ds.StartControl(); err != nil {
		fmt.Fprintf(os.Stderr, "helper StartControl: %v\n", err)
		return 1
	}
	defer ds.Close()

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)

	select {
	case <-sig:
	case <-ds.Done():
	}
	return 0
}

func TestAutoDaemonWithNoLeaseExits(t *testing.T) {
	t.Run("after_failed_missing_profile_lease", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}

		ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles})
		ds.control.idleDaemon = 100 * time.Millisecond
		if err := ds.StartControl(); err != nil {
			t.Fatalf("StartControl: %v", err)
		}
		defer ds.Close()

		lease, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "missing-prof", "m1", "session", 701, io.Discard)
		if ok {
			lease.Close()
			t.Fatal("expected missing profile lease acquire to fail")
		}

		select {
		case <-ds.Done():
		case <-time.After(1 * time.Second):
			t.Fatal("auto-daemon with zero granted leases did not exit within 1s after failed /lease")
		}
	})

	t.Run("never_receives_any_request", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}

		ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles})
		ds.control.idleDaemon = 100 * time.Millisecond
		if err := ds.StartControl(); err != nil {
			t.Fatalf("StartControl: %v", err)
		}
		defer ds.Close()

		select {
		case <-ds.Done():
		case <-time.After(1 * time.Second):
			t.Fatal("auto-daemon that never received any request did not exit within 1s")
		}
	})
}

func TestConcurrentAcquireVsIdleExpire(t *testing.T) {
	t.Run("atomic_no_mid_grant_kill", func(t *testing.T) {
		for round := range 5 {
			state := t.TempDir()
			profiles := filepath.Join(state, "profiles")
			if err := os.MkdirAll(profiles, 0o700); err != nil {
				t.Fatal(err)
			}
			writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n")

			ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
				time.Sleep(5 * time.Millisecond)
				return &adapter.Instance{Profile: o.Profile, Port: 44301}, nil
			}})
			ds.control.idleDaemon = 15 * time.Millisecond
			if err := ds.StartControl(); err != nil {
				t.Fatalf("round %d StartControl: %v", round, err)
			}

			sockPath := ds.control.sockPath
			payload, _ := json.Marshal(daemonclient.LeaseRequest{Profile: "gw", Model: "m1", Role: "session", LauncherPID: 800 + round})

			const workers = 8
			errCh := make(chan string, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					time.Sleep(time.Duration(idx*3) * time.Millisecond)
					tr := &http.Transport{
						DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
							var d net.Dialer
							return d.DialContext(ctx, "unix", sockPath)
						},
						DisableKeepAlives: true,
					}
					defer tr.CloseIdleConnections()
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/lease", bytes.NewReader(payload))
					req.Header.Set("Content-Type", "application/json")
					resp, err := (&http.Client{Transport: tr}).Do(req)
					if err != nil {
						return
					}
					defer resp.Body.Close()

					if resp.StatusCode == http.StatusServiceUnavailable {
						if got := resp.Header.Get("X-Ccmorph-Draining"); got != "1" {
							errCh <- fmt.Sprintf("round %d worker %d: 503 missing X-Ccmorph-Draining=1, got %q", round, idx, got)
							return
						}
						raw, _ := io.ReadAll(resp.Body)
						var body map[string]any
						if err := json.Unmarshal(raw, &body); err != nil {
							errCh <- fmt.Sprintf("round %d worker %d: invalid 503 json %q: %v", round, idx, string(raw), err)
							return
						}
						if dr, _ := body["draining"].(bool); !dr || body["error"] != "daemon draining" {
							errCh <- fmt.Sprintf("round %d worker %d: unexpected 503 body %q", round, idx, string(raw))
						}
						return
					}

					br := bufio.NewReader(resp.Body)
					line, err := br.ReadBytes('\n')
					if err != nil {
						return
					}
					var lr daemonclient.LeaseResponse
					if err := json.Unmarshal(line, &lr); err != nil || !lr.OK {
						errCh <- fmt.Sprintf("round %d worker %d: unexpected 200 line %q err=%v", round, idx, string(line), err)
						return
					}
					streamDone := make(chan struct{})
					go func() {
						_, _ = io.Copy(io.Discard, br)
						close(streamDone)
					}()
					select {
					case <-streamDone:
						errCh <- fmt.Sprintf("round %d worker %d: granted lease was killed mid-grant", round, idx)
					case <-time.After(35 * time.Millisecond):
						cancel()
						<-streamDone
					}
				}(i)
			}
			wg.Wait()
			close(errCh)
			for msg := range errCh {
				ds.Close()
				t.Fatal(msg)
			}

			select {
			case <-ds.Done():
			case <-time.After(2 * time.Second):
				ds.Close()
				t.Fatalf("round %d: daemon did not exit after all leases closed", round)
			}
			ds.Close()
		}
	})

	t.Run("acquire_retries_onto_replacement", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n")

		helperCore := filepath.Join(t.TempDir(), "ccmorph-core-helper")
		wrapper := "#!/bin/sh\nexec '" + os.Args[0] + "' -- \"$@\"\n"
		if err := os.WriteFile(helperCore, []byte(wrapper), 0o700); err != nil {
			t.Fatal(err)
		}
		binID := bridge.BinaryIdentity(helperCore, testCoreVersion)
		t.Setenv("CCMORPH_TEST_DAEMON_HELPER", "1")
		t.Setenv("CCMORPH_TEST_DAEMON_BIN_ID", binID)
		t.Cleanup(func() {
			_ = daemonclient.SendDaemonDrain(daemonclient.DaemonSocketPath(state))
		})

		ds1 := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
			return &adapter.Instance{Profile: o.Profile, Port: 44301}, nil
		}})
		ds1.control.binID = binID
		ds1.control.idleDaemon = 25 * time.Millisecond
		if err := ds1.StartControl(); err != nil {
			t.Fatalf("ds1 StartControl: %v", err)
		}
		defer ds1.Close()

		const workers = 6
		errCh := make(chan string, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				time.Sleep(time.Duration(idx*8) * time.Millisecond)
				var errBuf bytes.Buffer
				lease, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), helperCore, testCoreVersion, state, profiles, "gw", "m1", "session", 900+idx, &errBuf)
				if !ok {
					errCh <- fmt.Sprintf("worker %d AcquireDaemonLease failed: %q", idx, errBuf.String())
					return
				}
				defer lease.Close()
				if lease.Port != "44301" && lease.Port != "44302" {
					errCh <- fmt.Sprintf("worker %d unexpected port %q", idx, lease.Port)
					return
				}
				time.Sleep(40 * time.Millisecond)
				if lease.Dead() {
					errCh <- fmt.Sprintf("worker %d lease on port %s died mid-hold", idx, lease.Port)
				}
			}(i)
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			t.Fatal(msg)
		}
	})
}

func TestDaemonControlLockInheritsWithoutDeadlockAndSerializes(t *testing.T) {
	t.Run("inherited_fd_no_deadlock", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(daemonclient.DaemonRunDir(state), 0o700); err != nil {
			t.Fatal(err)
		}
		lockPath := daemonclient.DaemonLockPath(state)
		parentLF, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer parentLF.Close()
		if err := syscall.Flock(int(parentLF.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		defer syscall.Flock(int(parentLF.Fd()), syscall.LOCK_UN)

		dupFD, err := syscall.Dup(int(parentLF.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(daemonclient.DaemonLockFDEnv, strconv.Itoa(dupFD))

		ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles})
		ds.control.idleDaemon = 0
		if err := ds.StartControl(); err != nil {
			_ = syscall.Close(dupFD)
			t.Fatalf("StartControl with inherited lock fd failed: %v", err)
		}
		defer ds.Close()

		if got := os.Getenv(daemonclient.DaemonLockFDEnv); got != "" {
			t.Fatalf("%s not cleared after StartControl: %q", daemonclient.DaemonLockFDEnv, got)
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(dupFD, &st); err == nil {
			t.Fatalf("inherited lock fd %d was not closed by StartControl", dupFD)
		}

		probeLF, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer probeLF.Close()
		if err := syscall.Flock(int(probeLF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			_ = syscall.Flock(int(probeLF.Fd()), syscall.LOCK_UN)
			t.Fatal("parent lost flock ownership; child must close inherited fd without LOCK_UN")
		}
	})

	t.Run("concurrent_start_control_serializes", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(daemonclient.DaemonRunDir(state), 0o700); err != nil {
			t.Fatal(err)
		}
		lockPath := daemonclient.DaemonLockPath(state)
		holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
			holder.Close()
			t.Fatal(err)
		}

		ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true})
		started := make(chan error, 1)
		go func() {
			started <- ds.StartControl()
		}()

		select {
		case err := <-started:
			_ = syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
			holder.Close()
			ds.Close()
			t.Fatalf("StartControl bypassed DaemonLockPath flock (err=%v)", err)
		case <-time.After(80 * time.Millisecond):
		}

		_ = syscall.Flock(int(holder.Fd()), syscall.LOCK_UN)
		holder.Close()

		select {
		case err := <-started:
			if err != nil {
				t.Fatalf("StartControl after lock release: %v", err)
			}
			defer ds.Close()
		case <-time.After(2 * time.Second):
			t.Fatal("StartControl did not complete after DaemonLockPath was released")
		}
		if _, err := daemonclient.ProbeDaemonHealth(ds.control.sockPath); err != nil {
			t.Fatalf("daemon unhealthy after serialized StartControl: %v", err)
		}
	})
}

func TestDaemonServeErrorLogsAndMarksClosed(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}

	var logMu sync.Mutex
	var logs bytes.Buffer
	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true, Logf: func(format string, args ...any) {
		logMu.Lock()
		fmt.Fprintf(&logs, format+"\n", args...)
		logMu.Unlock()
	}})
	if err := ds.StartControl(); err != nil {
		t.Fatalf("StartControl: %v", err)
	}
	defer ds.Close()

	ds.mu.Lock()
	ln := ds.control.ln
	ds.mu.Unlock()
	if err := ln.Close(); err != nil {
		t.Fatalf("ln.Close: %v", err)
	}

	select {
	case <-ds.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not close done channel after unexpected Serve error")
	}

	logMu.Lock()
	gotLogs := logs.String()
	logMu.Unlock()
	if !strings.Contains(gotLogs, "control socket serve failed") {
		t.Fatalf("expected Serve error log, got %q", gotLogs)
	}
}

func TestDaemonCloseDrainsPooledInstancesConcurrentlyAudit22(t *testing.T) {
	entered := make(chan struct{}, 2)
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"object":"list","data":[{"id":"m1","object":"model","supported_endpoints":["/v1/chat/completions"]}]}`)
		case "/v1/chat/completions":
			entered <- struct{}{}
			<-finish
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	state := t.TempDir()
	ds := NewServer(ServerConfig{StateDir: state, Supervised: true})
	defer ds.Close()
	unblock := sync.OnceFunc(func() { close(finish) })
	defer unblock()
	ctx, cancel := context.WithTimeout(t.Context(), bridge.StopWaitBudget)
	defer cancel()
	drained := make(chan error, 2)
	var instances []*adapter.Instance
	for _, profile := range []string{"one", "two"} {
		writeGatewayConf(t, state, profile, "type=apikey\nbase_url="+upstream.URL+"\n"+"api_"+"key=test-key\n")
		id, port, err := ds.AcquireProfile(ctx, profile, "m1", daemonclient.RoleSession, 0)
		if err != nil {
			t.Fatalf("acquire %s: %v", profile, err)
		}
		defer ds.ReleaseLease(id)
		ds.mu.Lock()
		instances = append(instances, ds.pool.profiles[profile].inst)
		ds.mu.Unlock()
		go func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+"/v1/messages",
				strings.NewReader(`{"model":"m1","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				drained <- err
				return
			}
			req.Header.Set("x-api-key", "test-key")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				defer resp.Body.Close()
				_, err = io.Copy(io.Discard, resp.Body)
				if err == nil && resp.StatusCode != http.StatusOK {
					err = fmt.Errorf("unexpected stream status %d", resp.StatusCode)
				}
			}
			drained <- err
		}()
	}
	for range instances {
		select {
		case <-entered:
		case err := <-drained:
			t.Fatalf("stream finished before shutdown: %v", err)
		case <-ctx.Done():
			t.Fatal("stream did not reach upstream")
		}
	}
	closed := make(chan struct{})
	go func() {
		ds.Close()
		close(closed)
	}()

	// Both instances must enter shutdown while both streams are still blocked.
	// Sequential shutdown cannot meet this barrier before forcing the first stream closed.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for instances[0].Alive() || instances[1].Alive() {
		select {
		case <-tick.C:
		case err := <-drained:
			t.Fatalf("one stream ended before both instances began closing: %v", err)
		case <-ctx.Done():
			t.Fatal("both instances did not start closing")
		}
	}
	unblock()
	for range instances {
		if err := <-drained; err != nil {
			t.Fatalf("active stream did not drain: %v", err)
		}
	}
	select {
	case <-closed:
	case <-ctx.Done():
		t.Fatal("server did not finish closing after both streams drained")
	}
}

func TestDaemonCloseStopsEvictedLeasedInstanceAudit23(t *testing.T) {
	state := t.TempDir()
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")
	inst := &adapter.Instance{Profile: "gw", Port: 41234}
	t.Cleanup(inst.Close)
	ds := NewServer(ServerConfig{StateDir: state, Supervised: true,
		StartInst: func(context.Context, adapter.InstanceOptions) (*adapter.Instance, error) {
			return inst, nil
		},
	})
	t.Cleanup(ds.Close)
	for _, role := range []string{daemonclient.RoleSession, daemonclient.RoleSubagent} {
		id, _, err := ds.AcquireProfile(t.Context(), "gw", "m1", role, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ds.ReleaseLease(id) })
	}
	ds.Evict("gw")
	if !inst.Alive() {
		t.Fatal("eviction closed the adapter before its leases drained")
	}
	ds.Close()
	if inst.Alive() {
		t.Fatal("evicted adapter survived daemon shutdown with active leases")
	}
}

func TestDaemonCloseGracefulShutdownAndTimeoutFallback(t *testing.T) {
	t.Run("graceful_waits_for_inflight", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n")

		entered := make(chan struct{})
		release := make(chan struct{})
		ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
			close(entered)
			<-release
			return &adapter.Instance{Profile: o.Profile, Port: 44401}, nil
		}})
		ds.control.shutdownTimeout = 2 * time.Second
		if err := ds.StartControl(); err != nil {
			t.Fatal(err)
		}

		sockPath := ds.control.sockPath
		respCh := make(chan *http.Response, 1)
		errCh := make(chan error, 1)
		go func() {
			tr := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", sockPath)
				},
				DisableKeepAlives: true,
			}
			defer tr.CloseIdleConnections()
			payload, _ := json.Marshal(daemonclient.LeaseRequest{Profile: "gw", Model: "m1", Role: "session", LauncherPID: 951})
			req, _ := http.NewRequest(http.MethodPost, "http://daemon/lease", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Transport: tr}).Do(req)
			if err != nil {
				errCh <- err
				return
			}
			respCh <- resp
		}()

		<-entered
		closed := make(chan struct{})
		go func() {
			ds.Close()
			close(closed)
		}()

		select {
		case <-closed:
			t.Fatal("Close returned before in-flight handler finished graceful shutdown")
		case <-time.After(40 * time.Millisecond):
		}

		close(release)
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("Close did not finish after in-flight handler returned")
		}

		select {
		case err := <-errCh:
			t.Fatalf("in-flight client got transport error instead of graceful 503: %v", err)
		case resp := <-respCh:
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("X-Ccmorph-Draining") != "1" {
				t.Fatalf("expected graceful 503 draining response, got status=%d header=%q", resp.StatusCode, resp.Header.Get("X-Ccmorph-Draining"))
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for in-flight client response")
		}
	})

	t.Run("timeout_falls_back_to_force_close", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n")

		entered := make(chan struct{})
		unblock := make(chan struct{})
		allowFinish := sync.OnceFunc(func() { close(unblock) })
		defer allowFinish()

		ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
			close(entered)
			<-unblock
			return &adapter.Instance{Profile: o.Profile, Port: 44402}, nil
		}})
		ds.control.shutdownTimeout = 80 * time.Millisecond
		if err := ds.StartControl(); err != nil {
			t.Fatal(err)
		}

		sockPath := ds.control.sockPath
		clientDone := make(chan struct{})
		go func() {
			defer close(clientDone)
			tr := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", sockPath)
				},
				DisableKeepAlives: true,
			}
			defer tr.CloseIdleConnections()
			payload, _ := json.Marshal(daemonclient.LeaseRequest{Profile: "gw", Model: "m1", Role: "session", LauncherPID: 952})
			req, _ := http.NewRequest(http.MethodPost, "http://daemon/lease", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Transport: tr}).Do(req)
			if err == nil {
				resp.Body.Close()
			}
		}()

		<-entered
		closed := make(chan struct{})
		go func() { ds.Close(); close(closed) }()
		select {
		case <-clientDone:
		case <-closed:
			t.Fatal("Close returned before the blocked startup finished")
		case <-time.After(daemonShutdownTimeout):
			t.Fatal("control shutdown did not disconnect the blocked client")
		}
		allowFinish()
		<-closed
	})
}

func TestUnsupervisedDaemonCannotTakeSupervisedSocket(t *testing.T) {
	state := t.TempDir()
	owner := NewServer(ServerConfig{StateDir: state, Supervised: true})
	t.Cleanup(owner.Close)
	if err := owner.StartControl(); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(owner.control.sockPath)
	if err != nil {
		t.Fatal(err)
	}
	newcomer := NewServer(ServerConfig{StateDir: state})
	t.Cleanup(newcomer.Close)
	if err := newcomer.StartControl(); err == nil || !strings.Contains(err.Error(), "supervised") {
		t.Errorf("unsupervised StartControl = %v, want supervised-owner error", err)
	}
	after, err := os.Lstat(owner.control.sockPath)
	if err != nil || !os.SameFile(before, after) {
		t.Errorf("control socket was replaced: stat error = %v", err)
	}
	h, err := daemonclient.ProbeDaemonHealth(owner.control.sockPath)
	if err != nil || !h.Supervised || h.Draining {
		t.Errorf("owner /health = %+v, %v; want healthy supervised daemon", h, err)
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !owner.supervised || owner.control.closed || owner.control.draining {
		t.Errorf("owner supervised=%v closed=%v draining=%v, want true, false, false", owner.supervised, owner.control.closed, owner.control.draining)
	}
}

func TestDaemonWithFailedHealthProbeKeepsLiveSocket(t *testing.T) {
	state := t.TempDir()
	newcomer := NewServer(ServerConfig{StateDir: state})
	t.Cleanup(newcomer.Close)
	if err := os.MkdirAll(filepath.Dir(newcomer.control.sockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", newcomer.control.sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	})}
	t.Cleanup(func() { _ = srv.Close() })
	go func() { _ = srv.Serve(ln) }()
	before, err := os.Lstat(newcomer.control.sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := newcomer.StartControl(); err == nil || !strings.Contains(err.Error(), "health status 503") {
		t.Errorf("StartControl = %v, want health probe error", err)
	}
	after, err := os.Lstat(newcomer.control.sockPath)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("control socket was replaced: stat error = %v", err)
	}
}

func TestDaemonReclaimsStaleControlSocket(t *testing.T) {
	ds := NewServer(ServerConfig{StateDir: t.TempDir()})
	t.Cleanup(ds.Close)
	sock := ds.control.sockPath
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ds.StartControl(); err != nil {
		t.Fatalf("StartControl with stale socket: %v", err)
	}
	if _, err := daemonclient.ProbeDaemonHealth(sock); err != nil {
		t.Fatalf("replacement /health: %v", err)
	}
}

func TestDaemonHandlersValidationAndEvict(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	ds := NewServer(ServerConfig{StateDir: state, ProfileDirs: "", Supervised: true, StartInst: func(_ context.Context, o adapter.InstanceOptions) (*adapter.Instance, error) {
		switch o.Model {
		case "refused-model":
			return nil, &adapter.RefusalError{Refused: true, Message: "refused by test"}
		case "m2":
			return &adapter.Instance{Profile: o.Profile}, nil
		}
		return &adapter.Instance{Profile: o.Profile, Port: 41111}, nil
	}})
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	// Duplicate supervised StartControl with same binary returns nil cleanly.
	dsDup := NewServer(ServerConfig{StateDir: state, ProfileDirs: profiles, Supervised: true})
	if err := dsDup.StartControl(); err != nil {
		t.Fatalf("coexisting supervised StartControl: %v", err)
	}
	dsDup.Close()

	// Method checks & bad requests on handlers.
	rec := httptest.NewRecorder()
	controlAPI{ds}.handleEvict(rec, httptest.NewRequest(http.MethodGet, "/evict", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /evict status=%d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	controlAPI{ds}.handleEvict(rec, httptest.NewRequest(http.MethodPost, "/evict", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty POST /evict status=%d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	controlAPI{ds}.handleDrain(rec, httptest.NewRequest(http.MethodGet, "/drain", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /drain status=%d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	controlAPI{ds}.handleLease(rec, httptest.NewRequest(http.MethodGet, "/lease", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /lease status=%d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	controlAPI{ds}.handleLease(rec, httptest.NewRequest(http.MethodPost, "/lease", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty POST /lease status=%d, want 400", rec.Code)
	}

	// Acquire + evict via client endpoint.
	id, port, err := ds.AcquireProfile(t.Context(), "gw", "m1", "session", 1234)
	if err != nil || port != "41111" {
		t.Fatalf("AcquireProfile: (%d, %q, %v)", id, port, err)
	}
	daemonclient.EvictDaemonProfile(state, "gw")
	ds.ReleaseLease(id)
	ds.ReleaseLease(99999) // releasing unknown id is a no-op

	// Invalid profile name rejected.
	if _, _, err := ds.AcquireProfile(t.Context(), "../bad", "m", "session", 1); err == nil {
		t.Fatal("expected invalid profile name error")
	}
	// Refusal error surfaces refused=true in /lease NDJSON.
	lease, ok := daemonclient.AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "refused-model", "session", 555, io.Discard)
	if ok || !lease.Refused {
		t.Fatalf("expected refused lease, got ok=%v refused=%v", ok, lease.Refused)
	}
	// Zero port from startInst returns error.
	if _, _, err := ds.AcquireProfile(t.Context(), "gw", "m2", "session", 556); err == nil || !strings.Contains(err.Error(), "named no port") {
		t.Fatalf("expected named no port error, got %v", err)
	}
}

func TestRunDaemonFlagErrorAndIdleExit(t *testing.T) {
	if rc := RunDaemon([]string{"--no-such-flag"}, testCoreVersion); rc != 2 {
		t.Fatalf("RunDaemon bad flag rc=%d, want 2", rc)
	}
	state := t.TempDir()
	done := make(chan int, 1)
	go func() {
		done <- RunDaemon([]string{"--state-dir", state, "--idle-seconds", "1"}, testCoreVersion)
	}()
	deadline := time.Now().Add(2 * time.Second)
	sockPath := daemonclient.DaemonSocketPath(state)
	for time.Now().Before(deadline) {
		if _, err := daemonclient.ProbeDaemonHealth(sockPath); err == nil {
			_ = daemonclient.SendDaemonDrain(sockPath)
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case rc := <-done:
		if rc != 0 {
			t.Fatalf("RunDaemon rc=%d, want 0", rc)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunDaemon did not exit after drain")
	}
}

func TestSubTokenCancellationStopsAuthProcessGroup(t *testing.T) {
	dir := t.TempDir()
	fakeClaude := filepath.Join(dir, "claude")
	if err := os.WriteFile(fakeClaude, []byte(`#!/bin/sh
[ "$1 $2" = "auth status" ] || exit 1
/bin/sleep 60 &
child=$!
printf '%s %s\n' "$$" "$child"
wait "$child"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ready, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ready.Close()
	defer stdout.Close()
	const bound = 3 * time.Second
	if err := ready.SetReadDeadline(time.Now().Add(bound)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	expired := errors.New("token expired")
	done := make(chan error, 1)
	go func() {
		_, err := SubToken(ctx, dir, func(string) (string, string, error) { return "", "", expired },
			func(ctx context.Context, dir string, args ...string) *exec.Cmd {
				cmd := ClaudeAuthCmd(ctx, dir, args...)
				cmd.Stdout = stdout
				return cmd
			})
		done <- err
	}()
	var leader, child int
	if _, err := fmt.Fscanln(ready, &leader, &child); err != nil || leader <= 0 || child <= 0 {
		t.Fatalf("fake Claude did not report its PIDs: %d, %d, %v", leader, child, err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, expired) {
			t.Errorf("SubToken error = %v, want expired token", err)
		}
	case <-time.After(bound):
		_ = syscall.Kill(child, syscall.SIGKILL)
		_ = syscall.Kill(leader, syscall.SIGKILL)
		<-done
		t.Fatal("SubToken did not return promptly after cancellation")
	}
	if err := syscall.Kill(leader, 0); err != syscall.ESRCH {
		t.Errorf("auth leader %d was not reaped: %v", leader, err)
	}
	// The system reaper may not have removed the killed orphan on Linux yet.
	state, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(child)).Output()
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || len(exitErr.Stderr) != 0) {
		t.Fatal(err)
	}
	if stat := strings.TrimSpace(string(state)); stat != "" && !strings.HasPrefix(stat, "Z") {
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Fatalf("auth descendant %d survived cancellation: %s", child, stat)
	}
}

func TestResolveHelpersAndNonGatewayPaths(t *testing.T) {
	// ServesProfileType & NativeBase
	for typ, want := range map[string]bool{"token": true, "apikey": true, "proxy": true, "provider": true, "sub": true, "bogus": false} {
		if got := ServesProfileType(typ); got != want {
			t.Fatalf("ServesProfileType(%q)=%v, want %v", typ, got, want)
		}
	}
	if _, err := targetFromMeta(&CachedConfMeta{Type: "bogus"}, defaultAnthropicURL); !errors.Is(err, ErrNotServed) {
		t.Fatalf("TargetFromMeta(bogus) err=%v, want ErrNotServed", err)
	}
	if b, nat := NativeBase(""); !nat || b != "https://api.anthropic.com" {
		t.Fatalf("NativeBase('')=(%q,%v)", b, nat)
	}
	if _, _, err := prepareGatewayTarget([]string{"ANTHROPIC_BASE_URL=://bad"}, agentproxy.Target{}, "p"); err == nil {
		t.Fatal("expected invalid base URL error")
	}
	if got := AdapterModelHint(agentproxy.Target{Base: &defaultAnthropicURL, Tiers: map[string]string{"opus": "real-opus"}}, agentproxy.Pick{Word: "p", Model: "opus"}); got != "real-opus" {
		t.Fatalf("AdapterModelHint(opus)=%q, want real-opus", got)
	}
	if got := AdapterModelHint(agentproxy.Target{Base: &defaultAnthropicURL}, agentproxy.Pick{Word: "p", Model: "opus"}); got != "" {
		t.Fatalf("AdapterModelHint(unmapped tier)=%q, want empty", got)
	}

	// BridgeGone
	if BridgeGone(nil) {
		t.Fatal("BridgeGone(nil) must be false")
	}
	if BridgeGone(&bridge.SharedBridge{PID: strconv.Itoa(os.Getpid())}) {
		t.Fatal("BridgeGone(self) must be false")
	}

	// SubToken refresh path
	reads := 0
	authRan := false
	tok, err := SubToken(context.Background(), t.TempDir(), func(string) (string, string, error) {
		reads++
		if reads == 1 {
			return "", "", errors.New("token expired")
		}
		return "fresh-tok", "", nil
	}, func(ctx context.Context, dir string, args ...string) *exec.Cmd {
		authRan = true
		return exec.CommandContext(ctx, "true")
	})
	if err != nil || tok != "fresh-tok" || !authRan {
		t.Fatalf("SubToken refresh=(%q,%v) authRan=%v", tok, err, authRan)
	}

	// ClaudeAuthCmd builds command with CLAUDE_CONFIG_DIR and isolates non-interactive auth subcommands.
	cmd := ClaudeAuthCmd(context.Background(), "/tmp/cfg", "status")
	if !strings.Contains(strings.Join(cmd.Env, "\n"), "CLAUDE_CONFIG_DIR=/tmp/cfg") {
		t.Fatalf("ClaudeAuthCmd missing CLAUDE_CONFIG_DIR: %v", cmd.Env)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.WaitDelay != time.Second || cmd.Cancel == nil {
		t.Fatalf("non-interactive ClaudeAuthCmd should set Setpgid, WaitDelay, and group-kill Cancel")
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("Cancel before Start should be nil-safe: %v", err)
	}
	loginCmd := ClaudeAuthCmd(context.Background(), "/tmp/cfg", "login")
	if loginCmd.SysProcAttr != nil && loginCmd.SysProcAttr.Setpgid {
		t.Fatal("interactive ClaudeAuthCmd(login) must keep foreground TTY process group")
	}

	// ResolveNonGatewayTarget error cases & provider bridge path
	if _, _, _, err := resolveNonGatewayTarget(context.Background(), "token", nil, agentproxy.Target{}, "", "", "", "", "", "p", nil); err == nil {
		t.Fatal("expected missing OAuth token error")
	}
	if _, _, _, err := resolveNonGatewayTarget(context.Background(), "unknown", nil, agentproxy.Target{}, "", "", "", "", "", "p", nil); err == nil {
		t.Fatal("expected unsupported type error")
	}

	// Provider bridge resolution with fake core & cliproxyapi
	dir, libexec, bin := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "auth", "prov"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeGatewayConf(t, dir, "prov", "type=provider\nprovider=antigravity\n")
	sleeper := exec.Command("sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sleeper.Process.Kill()
		_ = sleeper.Wait()
	})
	core := filepath.Join(libexec, "ccmorph-core")
	coreScript := "#!/bin/sh\n[ \"$2\" = bridge-start ] || exit 1\n" +
		"printf 'PID=%s\\nPORT=4242\\nKEY=k-bridge\\nTMPDIR=%s\\n' '" + strconv.Itoa(sleeper.Process.Pid) + "' '" + libexec + "/ccmorph-bridge-x'\n"
	if err := os.WriteFile(core, []byte(coreScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	ds := NewServer(ServerConfig{StateDir: dir, ProfileDirs: filepath.Join(dir, "profiles"), Supervised: true, Core: core})
	defer ds.Close()
	resolve := ds.routes.Resolve
	pt, err := resolve(agentproxy.Pick{Word: "prov"})
	if err != nil || pt.Key != "k-bridge" || pt.Base.Host != "127.0.0.1:4242" {
		t.Fatalf("provider resolve = (%+v, %v)", pt, err)
	}
	// Evicting nonGW marks entry evicted cleanly.
	ds.Evict("prov")
	pt.Release()
}
