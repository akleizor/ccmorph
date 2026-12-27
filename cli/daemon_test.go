package cli

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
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

	l1, ok := acquireDaemonLease("", state, profiles, "gw", "m1", "session", 11111, io.Discard)
	if !ok || l1.Port != "41234" {
		t.Fatalf("session lease failed: ok=%v port=%q", ok, l1.Port)
	}
	l2, ok := acquireDaemonLease("", state, profiles, "gw", "m2", "subagent", 22222, io.Discard)
	if !ok || l2.Port != "41234" {
		t.Fatalf("subagent lease failed: ok=%v port=%q", ok, l2.Port)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("startInst called %d times, want 1 shared instance", got)
	}

	if prof := daemonSessionProfile(state, 11111); prof != "gw" {
		t.Fatalf("session 11111 profile = %q, want gw", prof)
	}
	if prof := daemonSessionProfile(state, 22222); prof != "" {
		t.Fatalf("subagent 22222 must not appear in sessions map, got %q", prof)
	}

	l1.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && daemonSessionProfile(state, 11111) != "" {
		time.Sleep(15 * time.Millisecond)
	}
	if prof := daemonSessionProfile(state, 11111); prof != "" {
		t.Fatalf("closed session lease still reported: %q", prof)
	}
	l2.Close()

	// After idleProfile elapses with zero leases, the profile entry is evicted.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h, err := probeDaemonHealth(ds.sockPath)
		if err == nil && len(h.Profiles) == 0 && h.Leases == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h, _ := probeDaemonHealth(ds.sockPath)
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

	l1, ok := acquireDaemonLease("", state, profiles, "gw", "m1", "session", 101, io.Discard)
	if !ok || l1.Port != "42001" {
		t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
	}
	defer l1.Close()

	// Rotate the profile conf and bump mtime so confStamp changes.
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k2-rotated\n")
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(conf, future, future)

	l2, ok := acquireDaemonLease("", state, profiles, "gw", "m1", "session", 102, io.Discard)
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

	l1, ok := acquireDaemonLease("", state, profiles, "gw", "m1", "session", 301, io.Discard)
	if !ok || l1.Port != "43001" {
		t.Fatalf("l1 = ok:%v port:%q", ok, l1.Port)
	}

	if err := sendDaemonDrain(ds1.sockPath); err != nil {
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

	l2, ok := acquireDaemonLease("", state, profiles, "gw", "m1", "session", 302, io.Discard)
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
	if _, err := probeDaemonHealth(ds2.sockPath); err != nil {
		t.Fatalf("ds1 shutdown broke ds2 socket: %v", err)
	}
}

func TestDaemonAutoIdleExitsWhenZeroLeases(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	_ = os.MkdirAll(profiles, 0o700)
	writeGatewayConf(t, state, "gw", "type=apikey\nbase_url=https://gw.test\napi_key=k\n")

	ds := newDaemonServer(state, profiles, false, nil)
	ds.idleDaemon = 50 * time.Millisecond
	ds.startInst = func(o adapter.InstanceOptions) (*adapter.Instance, error) {
		return &adapter.Instance{Profile: o.Profile, Port: 44001}, nil
	}
	if err := ds.StartControl(); err != nil {
		t.Fatal(err)
	}
	defer ds.Close()

	lease, ok := acquireDaemonLease("", state, profiles, "gw", "m1", "session", 401, io.Discard)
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
	h, err := probeDaemonHealth(daemonSocketPath(state))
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
	fp1 := ambientProxyFingerprint()
	if strings.Contains(fp1, "secret") || strings.Contains(fp1, "gateway.invalid") {
		t.Fatalf("fingerprint leaked raw env: %q", fp1)
	}
	t.Setenv("NO_PROXY", "")
	fp2 := ambientProxyFingerprint()
	if fp1 == fp2 {
		t.Fatalf("expected NO_PROXY change to change fingerprint, both = %q", fp1)
	}
}

