package cli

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
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

func writeGatewayConf(t *testing.T, state, name, body string) string {
	t.Helper()
	p := filepath.Join(state, name+".conf")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDaemonSharesInstanceAcrossLeasesAndTracksOnlySessions(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	var starts atomic.Int32
	ds := newDaemonServer(state, profiles, true, nil)
	ds.idleProfile = 50 * time.Millisecond
	ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		starts.Add(1)
		return &adapter.Instance{Profile: o.Profile, Port: 41234}, nil
	}
	if err := ds.StartControl(); err != nil {
		t.Fatalf("StartControl: %v", err)
	}
	defer ds.Close()

	l1, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 11111, io.Discard)
	if !ok || l1.Port != "41234" {
		t.Fatalf("session lease failed: ok=%v port=%q", ok, l1.Port)
	}
	l2, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m2", "subagent", 22222, io.Discard)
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
		h, err := daemonclient.ProbeDaemonHealth(ds.sockPath)
		if err == nil && len(h.Profiles) == 0 && h.Leases == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h, _ := daemonclient.ProbeDaemonHealth(ds.sockPath)
	t.Fatalf("expected idle profile eviction, still have health=%+v", h)
}

func TestDaemonConfChangeStartsFreshInstanceAndDrainsOld(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	conf := writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k1\n")

	var nextPort atomic.Int32
	nextPort.Store(42000)
	ds := newDaemonServer(state, profiles, true, nil)
	ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		p := int(nextPort.Add(1))
		return &adapter.Instance{Profile: o.Profile, Port: p}, nil
	}
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	l1, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 101, io.Discard)
	if !ok || l1.Port != "42001" {
		t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
	}
	defer l1.Close()

	// Rotate the profile conf and bump mtime so confStamp changes.
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k2-rotated\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(conf, future, future)

	l2, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 102, io.Discard)
	if !ok || l2.Port != "42002" {
		t.Fatalf("l2 after conf change = ok:%v port:%q, want 42002", ok, l2.Port)
	}
	defer l2.Close()
}

func TestDaemonDrainHandsOverSocketWhileKeepingActiveLease(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	ds1 := newDaemonServer(state, profiles, false, nil)
	ds1.idleDaemon = 0
	ds1.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 43001}, nil
	}
	if err := ds1.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds1.Close()

	l1, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 301, io.Discard)
	if !ok || l1.Port != "43001" {
		t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
	}

	if err := daemonclient.SendDaemonDrain(ds1.sockPath); err != nil {
		t.Fatalf("sendDaemonDrain: %v", err)
	}
	// ds1 must still be alive because l1 is open, yet its socket is unlinked.
	select {
	case <-ds1.Done():
		t.Fatal("ds1 exited while l1 was still active")
	case <-time.After(60 * time.Millisecond):
	}

	// A replacement daemon binds the same socket path immediately.
	ds2 := newDaemonServer(state, profiles, false, nil)
	ds2.idleDaemon = 0
	ds2.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 43002}, nil
	}
	if err := ds2.StartControl(); err != nil {
		t.Fatalf("ds2 StartControl: %v", err)
	}
	defer ds2.Close()

	l2, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 302, io.Discard)
	if !ok || l2.Port != "43002" {
		t.Fatalf("l2 on ds2 = ok:%v port:%q, want 43002", ok, l2.Port)
	}
	defer l2.Close()

	// Closing l1 lets ds1 finish draining without removing ds2's socket.
	l1.Close()
	select {
	case <-ds1.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("ds1 did not exit after its last lease closed")
	}
	if _, err := daemonclient.ProbeDaemonHealth(ds2.sockPath); err != nil {
		t.Fatalf("ds1 shutdown broke ds2 socket: %v", err)
	}
}

func TestDaemonHandoverDoesNotUnlinkReplacementSocket(t *testing.T) {
	for _, action := range []string{"drain", "close"} {
		t.Run(action, func(t *testing.T) {
			state := t.TempDir()
			profiles := filepath.Join(state, "profiles")
			if err := os.MkdirAll(profiles, 0o700); err != nil {
				t.Fatal(err)
			}
			writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

			ds1 := newDaemonServer(state, profiles, false, nil)
			ds1.idleDaemon = 0
			ds1.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
				return &adapter.Instance{Profile: o.Profile, Port: 43001}, nil
			}
			if err := ds1.StartControl(); err != nil {
				t.Fatal(err)
			}
			defer ds1.Close()

			var l1 *daemonclient.DaemonLease
			if action == "drain" {
				var ok bool
				l1, ok = daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 301, io.Discard)
				if !ok || l1.Port != "43001" {
					t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
				}
				defer l1.Close()
			}

			// Drain unlinks ds1's socket before closing its listener. Arrange the
			// same handover window deterministically: ds1's old path is gone while
			// its listener is still open, and ds2 binds the path in between.
			if err := os.Remove(ds1.sockPath); err != nil {
				t.Fatal(err)
			}

			ds2 := newDaemonServer(state, profiles, false, nil)
			ds2.idleDaemon = 0
			ds2.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
				return &adapter.Instance{Profile: o.Profile, Port: 43002}, nil
			}
			if err := ds2.StartControl(); err != nil {
				t.Fatalf("ds2 StartControl: %v", err)
			}
			defer ds2.Close()

			if action == "drain" {
				ds1.Drain()
			} else {
				ds1.Close()
			}

			if _, err := os.Stat(ds2.sockPath); err != nil {
				t.Fatalf("old daemon %s removed replacement socket: %v", action, err)
			}
			if _, err := daemonclient.ProbeDaemonHealth(ds2.sockPath); err != nil {
				t.Fatalf("replacement daemon unhealthy after old %s: %v", action, err)
			}
			l2, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 302, io.Discard)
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
				if _, err := daemonclient.ProbeDaemonHealth(ds2.sockPath); err != nil {
					t.Fatalf("ds1 shutdown after handover broke ds2 socket: %v", err)
				}
			}
		})
	}
}

func TestDaemonAutoIdleExitsWhenZeroLeases(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	ds := newDaemonServer(state, profiles, false, nil)
	ds.idleDaemon = 200 * time.Millisecond
	ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 44001}, nil
	}
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	lease, ok := daemonclient.AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 401, io.Discard)
	if !ok {
		t.Fatal("acquireDaemonLease failed")
	}
	lease.Close()

	select {
	case <-ds.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("auto-spawned daemon did not exit after idle timeout")
	}
}

func TestServeGatewayRoutesTranslatedProfileInProcessAndExposesDaemonSocket(t *testing.T) {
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

	l := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- l.serveIO([]string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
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

	// 1. External gateway HTTP client hits /p/gw/v1/messages (in-process shim + translator).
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

	// 2. Local daemon control socket is owned by the exact same `ccmorph serve` process.
	h, err := daemonclient.ProbeDaemonHealth(daemonclient.DaemonSocketPath(state))
	if err != nil {
		t.Fatalf("probeDaemonHealth: %v", err)
	}
	if !h.Supervised || h.PID != os.Getpid() {
		t.Fatalf("unexpected daemon health: %+v", h)
	}
}

func TestGatewayResolverCachesConfMetaPerStamp(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	confPath := writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://api.anthropic.com\n"+"api_"+"key=k1\nmodel=claude-sonnet-5-5\n")

	ds := newDaemonServer(state, profiles, true, nil)
	defer ds.Close()
	l := &launcher{dir: state, profileDirs: profiles, libexec: state}
	resolve := ds.gatewayResolver(l)

	t1, err := resolve(agentproxy.Pick{Word: "gw"})
	if err != nil || t1.Key != "k1" || t1.DefaultModel != "claude-sonnet-5-5" {
		t.Fatalf("first resolve = (%+v, %v)", t1, err)
	}
	// Cached entry must be populated and reused when conf stamp is unchanged.
	ds.mu.Lock()
	firstMeta := ds.confMeta["gw"]
	ds.mu.Unlock()
	if firstMeta == nil {
		t.Fatal("expected confMeta cache entry after first resolve")
	}

	t2, err := resolve(agentproxy.Pick{Word: "gw"})
	if err != nil || t2.Key != "k1" {
		t.Fatalf("second resolve = (%+v, %v)", t2, err)
	}
	ds.mu.Lock()
	secondMeta := ds.confMeta["gw"]
	ds.mu.Unlock()
	if secondMeta != firstMeta {
		t.Fatal("expected identical cached confMeta pointer when conf stamp is unchanged")
	}

	// Modifying conf updates stamp and refreshes cached metadata.
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://api.anthropic.com\n"+"api_"+"key=k2-longer\nmodel=claude-opus-5-5\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(confPath, future, future)

	t3, err := resolve(agentproxy.Pick{Word: "gw"})
	if err != nil || t3.Key != "k2-longer" || t3.DefaultModel != "claude-opus-5-5" {
		t.Fatalf("refreshed resolve = (%+v, %v)", t3, err)
	}
	ds.mu.Lock()
	thirdMeta := ds.confMeta["gw"]
	ds.mu.Unlock()
	if thirdMeta == firstMeta {
		t.Fatal("expected confMeta to refresh after conf stamp change")
	}
}

func TestDaemonAcquireProfileRetriesDifferentModelAfterFailure(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.example\n"+"api_"+"key=k1\n")

	ds := newDaemonServer(state, profiles, true, nil)
	defer ds.Close()
	ds.startInst = func(opts adapter.InstanceOptions) (*adapter.Instance, error) {
		if opts.Model == "bad-model" {
			return nil, errors.New("model 'bad-model' is unusable")
		}
		return &adapter.Instance{Port: 43210}, nil
	}

	if _, _, err := ds.acquireProfile("gw", "bad-model", "session", 1); err == nil {
		t.Fatal("expected bad-model acquire to fail")
	}
	id, port, err := ds.acquireProfile("gw", "good-model", "session", 2)
	if err != nil || port != "43210" {
		t.Fatalf("good-model retry = (%d, %q, %v), want port 43210", id, port, err)
	}
	ds.releaseLease(id)
}

func TestDaemonAmbientProxyFingerprintTracksNoProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://user:secret@proxy.invalid:3128")
	t.Setenv("NO_PROXY", "gateway.invalid")
	fp1 := daemonclient.AmbientProxyFingerprint()
	if strings.Contains(fp1, "secret") || strings.Contains(fp1, "gateway.invalid") {
		t.Fatalf("fingerprint leaked raw env: %q", fp1)
	}
	t.Setenv("NO_PROXY", "")
	fp2 := daemonclient.AmbientProxyFingerprint()
	if fp1 == fp2 {
		t.Fatalf("expected NO_PROXY change to change fingerprint, both = %q", fp1)
	}
}

func TestAgentProxySurvivesServeRestartAndPortMove(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	t.Setenv("ANTHROPIC_BASE_URL", "")
	if err := router.SetEnabled(true); err != nil {
		t.Fatal(err)
	}

	var reqCount atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"demo-chat","object":"model","supported_endpoints":["/v1/chat/completions"]}]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), "hello-after-restart") && !strings.Contains(string(body), "hello-before-restart") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"missing prompt"}`))
				return
			}
			reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"demo-chat","choices":[{"index":0,"message":{"role":"assistant","content":"ok-turn"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":3}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url="+upstream.URL+"\napi_"+"key=k\nmodel=demo-chat\n")

	// Start serve #1 owning daemon.sock.
	ds1 := newDaemonServer(state, profiles, true, nil)
	if err := ds1.StartControl(); err != nil {
		t.Fatalf("ds1 StartControl: %v", err)
	}
	defer ds1.Close()

	// Stand-in executable libexec/ccmorph-core path (not a #! script so acquireAdapterLease uses daemon.sock).
	libexec := t.TempDir()
	coreBin := filepath.Join(libexec, "ccmorph-core")
	if err := os.WriteFile(coreBin, []byte("\x7fELF"), 0o700); err != nil {
		t.Fatal(err)
	}

	l := &launcher{
		dir:         state,
		profileDirs: profiles,
		libexec:     libexec,
		launcherPID: 54321,
	}
	defer l.stopHelpers()

	if !l.adapterStart("gw", "demo-chat") {
		t.Fatal("adapterStart failed")
	}
	port1 := l.adapterPort
	if port1 == "" {
		t.Fatal("expected non-empty initial adapter port")
	}

	env := l.agentProxyEnv("gw", []string{
		"ANTHROPIC_BASE_URL=http://127.0.0.1:" + port1,
		"ANTHROPIC_API_KEY=k",
	})
	proxyBase, _ := envGet(env, "ANTHROPIC_BASE_URL")
	if !strings.HasPrefix(proxyBase, "http://127.0.0.1:") || proxyBase == "http://127.0.0.1:"+port1 {
		t.Fatalf("expected agent proxy base URL distinct from adapter port %s, got %q", port1, proxyBase)
	}
	bashEnvPath, _ := envGet(env, "CLAUDE_ENV_FILE")
	if raw, err := os.ReadFile(bashEnvPath); err != nil || !strings.Contains(string(raw), "127.0.0.1:"+port1) {
		t.Fatalf("initial bash-env.sh missing port1 %s: err=%v body=%q", port1, err, string(raw))
	}

	postTurn := func(prompt string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, proxyBase+"/v1/messages",
			strings.NewReader(`{"model":"demo-chat","max_tokens":32,"messages":[{"role":"user","content":"`+prompt+`"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", "k")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/messages: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	if status, body := postTurn("hello-before-restart"); status != http.StatusOK || !strings.Contains(body, "ok-turn") {
		t.Fatalf("turn before restart: status=%d body=%s", status, body)
	}

	// Simulate ccmorph-serve restart (e.g. brew upgrade): ds1 shuts down, closing port1,
	// and ds2 binds daemon.sock with zero pre-warmed profile instances. If the OS
	// ever recycles port1 for ds2's first :0 listener, keep it open while allocating a
	// distinct ephemeral port so port2 != port1 without binding a non-:0 port in tests.
	ds1.Close()

	ds2 := newDaemonServer(state, profiles, true, nil)
	ds2.startInst = func(opts adapter.InstanceOptions) (*adapter.Instance, error) {
		inst, err := adapter.StartInstance(opts)
		if err == nil && strconv.Itoa(inst.Port) == port1 {
			defer inst.Close()
			return adapter.StartInstance(opts)
		}
		return inst, err
	}
	if err := ds2.StartControl(); err != nil {
		t.Fatalf("ds2 StartControl: %v", err)
	}
	// Close ds2 via t.Cleanup (after defer l.stopHelpers()) so tearing down
	// the server does not fire lease.lost into an active originWatch loop.
	t.Cleanup(ds2.Close)

	// Concurrent turns immediately after serve restart must all succeed without 502.
	const workers = 4
	errs := make(chan string, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, proxyBase+"/v1/messages",
				strings.NewReader(`{"model":"demo-chat","max_tokens":32,"messages":[{"role":"user","content":"hello-after-restart"}]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("x-api-key", "k")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errs <- err.Error()
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "ok-turn") {
				errs <- resp.Status + ": " + string(b)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("turn after serve restart failed: %s", msg)
	}

	l.mu.Lock()
	port2 := l.adapterPort
	l.mu.Unlock()
	if port2 == "" || port2 == port1 {
		t.Fatalf("expected adapter port to move off %s, got %q", port1, port2)
	}
	if prof := daemonclient.DaemonSessionProfile(state, 54321); prof != "gw" {
		t.Fatalf("restarted daemon missing re-acquired session lease for 54321: got %q, want gw", prof)
	}
	if h, err := daemonclient.ProbeDaemonHealth(ds2.sockPath); err != nil || h.Leases != 1 {
		t.Fatalf("expected exactly 1 coalesced session lease on ds2, got health=%+v err=%v", h, err)
	}
	if raw, err := os.ReadFile(bashEnvPath); err != nil || !strings.Contains(string(raw), "127.0.0.1:"+port2) {
		t.Fatalf("bash-env.sh not updated to port2 %s: err=%v body=%q", port2, err, string(raw))
	}
}

func TestSubagentTargetEvictsWhenDaemonClosesInProcess(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n")

	libexec := t.TempDir()
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte("\x7fELF"), 0o700); err != nil {
		t.Fatal(err)
	}

	ds1 := newDaemonServer(state, profiles, true, nil)
	ds1.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 45101}, nil
	}
	if err := ds1.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds1.Close()

	l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, launcherPID: 65432}
	h := &agentHop{targets: map[string]*target{}}
	defer h.stop()
	resolve := h.resolver(l)

	t1, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1"})
	if err != nil || t1.Base.Host != "127.0.0.1:45101" {
		t.Fatalf("first resolve = (%+v, %v), want 127.0.0.1:45101", t1, err)
	}
	t1.Release()

	// Closing ds1 in-process keeps os.Getpid() alive; lease.Dead() must still
	// notice the /lease stream EOF and re-resolve against ds2.
	ds1.Close()
	ds2 := newDaemonServer(state, profiles, true, nil)
	ds2.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 45102}, nil
	}
	if err := ds2.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds2.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		t2, err := resolve(agentproxy.Pick{Word: "gw", Model: "m1"})
		if err == nil && t2.Base.Host == "127.0.0.1:45102" {
			t2.Release()
			return
		}
		if t2.Release != nil {
			t2.Release()
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cached subagent target did not evict after in-process daemon restart")
}

func TestDaemonCorePrefersStableBrewOptPath(t *testing.T) {
	prefix := t.TempDir()
	cellarLibexec := filepath.Join(prefix, "Cellar", "ccmorph", "0.6.67", "libexec", "libexec")
	optLibexec := filepath.Join(prefix, "opt", "ccmorph", "libexec", "libexec")
	if err := os.MkdirAll(cellarLibexec, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(optLibexec, 0o700); err != nil {
		t.Fatal(err)
	}
	optCore := filepath.Join(optLibexec, "ccmorph-core")
	if err := os.WriteFile(optCore, []byte("\x7fELF"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := daemonCore(cellarLibexec); got != optCore {
		t.Fatalf("daemonCore(cellar) = %q, want %q", got, optCore)
	}
	plain := t.TempDir()
	wantPlain := filepath.Join(plain, "ccmorph-core")
	if got := daemonCore(plain); got != wantPlain {
		t.Fatalf("daemonCore(plain) = %q, want %q", got, wantPlain)
	}
}

func TestProactiveOriginWatchUpdatesBashEnvWhileIdleAndRouterOff(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// Router explicitly OFF and no monthly_budget_usd: daemon-backed gateway
	// sessions must still sit behind the lightweight session-local agent proxy.
	if err := router.SetEnabled(false); err != nil {
		t.Fatal(err)
	}

	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_"+"key=k\n")

	libexec := t.TempDir()
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte("\x7fELF"), 0o700); err != nil {
		t.Fatal(err)
	}

	ds1 := newDaemonServer(state, profiles, true, nil)
	ds1.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 46101}, nil
	}
	if err := ds1.StartControl(); err != nil {
		t.Fatalf("ds1 StartControl: %v", err)
	}
	defer ds1.Close()

	l := &launcher{
		dir:         state,
		profileDirs: profiles,
		libexec:     libexec,
		launcherPID: 61234,
	}
	defer l.stopHelpers()

	if !l.adapterStart("gw", "demo-chat") {
		t.Fatal("adapterStart failed")
	}
	env := l.agentProxyEnv("gw", []string{
		"ANTHROPIC_BASE_URL=http://127.0.0.1:46101",
		"ANTHROPIC_API_KEY=k",
	})
	proxyBase, _ := envGet(env, "ANTHROPIC_BASE_URL")
	if !strings.HasPrefix(proxyBase, "http://127.0.0.1:") || proxyBase == "http://127.0.0.1:46101" {
		t.Fatalf("router-off daemon gateway session bypassed agent proxy: base=%q", proxyBase)
	}
	bashEnvPath, _ := envGet(env, "CLAUDE_ENV_FILE")
	if raw, err := os.ReadFile(bashEnvPath); err != nil || !strings.Contains(string(raw), "127.0.0.1:46101") {
		t.Fatalf("initial bash-env.sh missing 46101: err=%v body=%q", err, string(raw))
	}

	// Simulate real launchd restart gap: ds1 shuts down, and ds2 starts 250ms later.
	// Note libexec/ccmorph-core is a non-executable dummy ELF so if ensureDaemonRunning
	// tried to spawn an orphan daemon instead of waiting for ds2, refresh would fail.
	ds1.Close()
	ds2 := newDaemonServer(state, profiles, true, nil)
	ds2.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 46102}, nil
	}
	ds2Started := make(chan struct{})
	go func() {
		defer close(ds2Started)
		time.Sleep(250 * time.Millisecond)
		_ = ds2.StartControl()
	}()
	// Close ds2 after defer l.stopHelpers() and after StartControl finishes so
	// neither originWatch nor the delayed StartControl races t.TempDir cleanup.
	t.Cleanup(func() {
		<-ds2Started
		ds2.Close()
	})

	// Without sending ANY HTTP request (session completely idle), the proactive
	// lease watcher must detect EOF, wait for ds2, re-acquire the lease, and
	// update bash-env.sh to 46102 automatically.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(bashEnvPath); err == nil && strings.Contains(string(raw), "127.0.0.1:46102") {
			l.mu.Lock()
			gotPort := l.adapterPort
			l.mu.Unlock()
			if gotPort == "46102" {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	raw, _ := os.ReadFile(bashEnvPath)
	t.Fatalf("idle bash-env.sh was not proactively updated to 46102: body=%q", string(raw))
}

// usageRowPath finds a usage row under the pinned state root whose content
// contains needle. The needle is a response id no other test uses, so only a
// row this test's own turn wrote can satisfy it — a row another test left in
// the shared root answers no.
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

// GH-2181: the in-process shim writes usage rows at paths.StateDir() —
// $XDG_STATE_HOME/ccmorph, else ~/.local/state/ccmorph — which CCMORPH_STATE_DIR
// never redirected. The daemon tests that served a turn appended their fixtures
// to the operator's real usage ledger. The binary's TestMain pins the root;
// this is that promise, served through the same gateway path that leaked: HOME
// points at a temp dir so the fallback root this test would pollute is its own,
// observable, and must stay empty.
func TestDaemonTurnKeepsUsageRowsOutOfHomeState(t *testing.T) {
	// The reviewed hole: a nonblank inherited XDG_STATE_HOME was kept as if it
	// were a harness pin, but a live ledger and a scratch override look the
	// same from here. The binary must own its root outright.
	if got, want := paths.StateDir(), filepath.Join(testStateRoot, "ccmorph"); got != want {
		t.Fatalf("GH-2181: this binary does not own its usage root: StateDir()=%s, TestMain pinned %s. An inherited XDG_STATE_HOME cannot be told apart from the operator's live ledger, so TestMain must pin a throwaway root unconditionally", got, want)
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

	l := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- l.serveIO([]string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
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

	// The row lands after the client has its bytes (server.go: the response is
	// the product, the row is bookkeeping), so wait for the write.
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

// staleIdentity re-stamps a core identity with an mtime one hour in the past:
// the same version and hash, strictly older than anything on disk now. It
// makes a freshly started daemon look like one that survived an in-place
// upgrade without inventing a second binary.
func staleIdentity(t *testing.T, id string) string {
	t.Helper()
	parts := strings.Split(id, "|")
	if len(parts) != 3 {
		t.Fatalf("unexpected core identity %q", id)
	}
	return parts[0] + "|" + strconv.FormatInt(time.Now().Add(-time.Hour).UnixNano(), 10) + "|" + parts[2]
}

func TestDaemonHealthReportsBinaryIdentityAndOutdated(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)

	ds := newDaemonServer(state, profiles, false, nil)
	defer ds.Close()

	health := func() map[string]any {
		t.Helper()
		rec := httptest.NewRecorder()
		ds.handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("health body is not json: %v (%s)", err, rec.Body.String())
		}
		return body
	}

	body := health()
	if got, _ := body["binary"].(string); got != bridge.CurrentCoreIdentity() {
		t.Fatalf("health binary = %q, want current core identity %q", got, bridge.CurrentCoreIdentity())
	}
	if got, _ := body["version"].(string); got != Version {
		t.Fatalf("health version = %q, want %q", got, Version)
	}
	if got, ok := body["outdated"].(bool); !ok || got {
		t.Fatalf("an unreplaced daemon binary must answer outdated false, got %v", body["outdated"])
	}

	// A release upgrade landed at the daemon's own path: the file answers
	// `--version` with a newer release than the daemon's captured identity.
	// The file's mtime equals the identity's (it is the same file on disk —
	// a stamp that only knows the running version would see a tie); only the
	// release read off the binary can order these (GH-2209 refusal).
	olderStart := strconv.FormatInt(time.Now().Add(-time.Hour).UnixNano(), 10)
	setDaemon := func(id string, diskRelease string) {
		t.Helper()
		ds.mu.Lock()
		ds.binID = id
		ds.versionProbe = func(string) string { return diskRelease }
		ds.mu.Unlock()
	}

	// Daemon at 0.6.73 started an hour ago; disk reports 0.6.74.
	setDaemon("0.6.73|"+olderStart+"|cafe2468", "0.6.74")
	body = health()
	if got, ok := body["outdated"].(bool); !ok || !got {
		t.Fatalf("a daemon whose path now holds a newer release must answer outdated true, got %v", body["outdated"])
	}

	// Disk reports an OLDER release written after start (a downgrade): the
	// release order wins over the newer mtime, the daemon is current.
	setDaemon("0.6.73|"+olderStart+"|cafe2468", "0.6.72")
	body = health()
	if got, ok := body["outdated"].(bool); !ok || got {
		t.Fatalf("an older release on disk is not an upgrade, outdated must be false, got %v", body["outdated"])
	}

	// Same release on disk, but the file was written after the daemon
	// started (the test binary's mtime is newer than olderStart): within one
	// release the order falls to mtime, so this rebuild is strictly newer.
	setDaemon("0.6.73|"+olderStart+"|cafe2468", "0.6.73")
	body = health()
	if got, ok := body["outdated"].(bool); !ok || !got {
		t.Fatalf("a same-release rebuild written after start orders newer by mtime, got %v", body["outdated"])
	}
}

// TestDaemonHelperProcess acts as a stand-in `ccmorph-core daemon` child when
// invoked by tests that exercise daemonclient.EnsureDaemonRunning -> StartControl across
// a real process boundary (including CCMORPH_DAEMON_LOCK_FD inheritance).
func TestDaemonHelperProcess(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_DAEMON_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 || args[0] != "daemon" {
		os.Exit(2)
	}
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	stateDir := fs.String("state-dir", "", "")
	profileDirs := fs.String("profile-dirs", "", "")
	_ = fs.Parse(args[1:])

	ds := newDaemonServer(*stateDir, *profileDirs, false, nil)
	if id := os.Getenv("CCMORPH_TEST_DAEMON_BIN_ID"); id != "" {
		ds.binID = id
	}
	ds.idleDaemon = 5 * time.Second
	ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 44302}, nil
	}
	if err := ds.StartControl(); err != nil {
		fmt.Fprintf(os.Stderr, "helper StartControl: %v\n", err)
		os.Exit(1)
	}
	defer ds.Close()

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)

	select {
	case <-sig:
	case <-ds.Done():
	}
	os.Exit(0)
}

func TestAutoDaemonWithNoLeaseExits(t *testing.T) {
	t.Run("after_failed_missing_profile_lease", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}

		ds := newDaemonServer(state, profiles, false, nil)
		ds.idleDaemon = 100 * time.Millisecond
		if err := ds.StartControl(); err != nil {
			t.Fatalf("StartControl: %v", err)
		}
		defer ds.Close()

		// Request a missing profile so no lease is ever granted.
		lease, ok := daemonclient.AcquireDaemonLease("", state, profiles, "missing-prof", "m1", "session", 701, io.Discard)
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

		ds := newDaemonServer(state, profiles, false, nil)
		ds.idleDaemon = 100 * time.Millisecond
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

			ds := newDaemonServer(state, profiles, false, nil)
			ds.idleDaemon = 15 * time.Millisecond
			ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
				time.Sleep(5 * time.Millisecond)
				return &adapter.Instance{Profile: o.Profile, Port: 44301}, nil
			}
			if err := ds.StartControl(); err != nil {
				t.Fatalf("round %d StartControl: %v", round, err)
			}

			sockPath := ds.sockPath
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
						// Socket already unlinked/closed by idle expire is valid.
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
					// Granted lease must NOT be killed mid-grant by expireIdleDaemon.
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

		// Tiny wrapper invoking this test binary's TestDaemonHelperProcess so
		// EnsureDaemonRunning spawns a real replacement daemon inheriting fd 3.
		helperCore := filepath.Join(t.TempDir(), "ccmorph-core-helper")
		wrapper := "#!/bin/sh\nexec '" + os.Args[0] + "' -test.run=^TestDaemonHelperProcess$ -- \"$@\"\n"
		if err := os.WriteFile(helperCore, []byte(wrapper), 0o700); err != nil {
			t.Fatal(err)
		}
		binID := bridge.BinaryIdentity(helperCore)
		t.Setenv("CCMORPH_TEST_DAEMON_HELPER", "1")
		t.Setenv("CCMORPH_TEST_DAEMON_BIN_ID", binID)
		t.Cleanup(func() {
			_ = daemonclient.SendDaemonDrain(daemonclient.DaemonSocketPath(state))
		})

		ds1 := newDaemonServer(state, profiles, false, nil)
		ds1.binID = binID
		ds1.idleDaemon = 25 * time.Millisecond
		ds1.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
			return &adapter.Instance{Profile: o.Profile, Port: 44301}, nil
		}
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
				lease, ok := daemonclient.AcquireDaemonLease(helperCore, state, profiles, "gw", "m1", "session", 900+idx, &errBuf)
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

		// Duplicate parent's flocked fd to simulate child inheritance via ExtraFiles.
		dupFD, err := syscall.Dup(int(parentLF.Fd()))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(daemonclient.DaemonLockFDEnv, strconv.Itoa(dupFD))

		ds := newDaemonServer(state, profiles, false, nil)
		ds.idleDaemon = 0
		if err := ds.StartControl(); err != nil {
			_ = syscall.Close(dupFD)
			t.Fatalf("StartControl with inherited lock fd failed: %v", err)
		}
		defer ds.Close()

		// Env var must be cleared and child's dup fd must be closed.
		if got := os.Getenv(daemonclient.DaemonLockFDEnv); got != "" {
			t.Fatalf("%s not cleared after StartControl: %q", daemonclient.DaemonLockFDEnv, got)
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(dupFD, &st); err == nil {
			t.Fatalf("inherited lock fd %d was not closed by StartControl", dupFD)
		}

		// Parent must STILL hold LOCK_EX (child closed dupFD without LOCK_UN).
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

		ds := newDaemonServer(state, profiles, true, nil)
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
		if _, err := daemonclient.ProbeDaemonHealth(ds.sockPath); err != nil {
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
	ds := newDaemonServer(state, profiles, true, func(format string, args ...any) {
		logMu.Lock()
		fmt.Fprintf(&logs, format+"\n", args...)
		logMu.Unlock()
	})
	if err := ds.StartControl(); err != nil {
		t.Fatalf("StartControl: %v", err)
	}
	defer ds.Close()

	// Simulate an unexpected listener failure while neither draining nor closed.
	ds.mu.Lock()
	ln := ds.ln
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
		ds := newDaemonServer(state, profiles, true, nil)
		ds.shutdownTimeout = 2 * time.Second
		ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
			close(entered)
			<-release
			return &adapter.Instance{Profile: o.Profile, Port: 44401}, nil
		}
		if err := ds.StartControl(); err != nil {
			t.Fatal(err)
		}

		sockPath := ds.sockPath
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

		// Close must wait for the in-flight handler instead of force-closing immediately.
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
		defer close(unblock)

		ds := newDaemonServer(state, profiles, true, nil)
		ds.shutdownTimeout = 80 * time.Millisecond
		ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
			close(entered)
			<-unblock
			return &adapter.Instance{Profile: o.Profile, Port: 44402}, nil
		}
		if err := ds.StartControl(); err != nil {
			t.Fatal(err)
		}

		sockPath := ds.sockPath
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
		start := time.Now()
		ds.Close()
		elapsed := time.Since(start)
		if elapsed > 1*time.Second {
			t.Fatalf("Close took %v, expected bounded fallback around 80ms", elapsed)
		}
		<-clientDone
	})
}
