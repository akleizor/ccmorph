package agentproxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/daemonclient"
)

type stubDaemonLease struct {
	mu     sync.Mutex
	closed bool
}

func (l *stubDaemonLease) Lost() <-chan struct{} { return nil }

func (l *stubDaemonLease) Dead() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *stubDaemonLease) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}

type leaseCall struct {
	profile, model string
}

func cleanEdgeEnv(base []string, extra ...string) []string {
	skip := map[string]bool{
		"HTTP_PROXY": true, "http_proxy": true, "HTTPS_PROXY": true, "https_proxy": true,
		"ALL_PROXY": true, "all_proxy": true, "NO_PROXY": true, "no_proxy": true,
	}
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range budget.WithoutTicketBudget(base) {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "RC_") || skip[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

func TestDirectEdgeGatewayHandoffThroughStubLeaseService(t *testing.T) {
	var mu sync.Mutex
	var calls []leaseCall
	var tookLease *stubDaemonLease
	r := newEdgeRig(t, func(e *Edge, r *edgeRig) {
		e.Parent, e.ParentStarted = os.Getpid(), "direct-edge-start"
		u, err := url.Parse(r.otherU)
		if err != nil {
			t.Fatal(err)
		}
		e.handoffs.leaseFn = func(_ context.Context, profile, model string) (string, lease, error) {
			l := &stubDaemonLease{}
			mu.Lock()
			calls = append(calls, leaseCall{profile, model})
			tookLease = l
			mu.Unlock()
			return "http://127.0.0.1:" + u.Port(), l, nil
		}
	})
	if calls := func() []leaseCall { mu.Lock(); defer mu.Unlock(); return append([]leaseCall(nil), calls...) }(); len(calls) != 0 {
		t.Fatalf("direct edge leased before any handoff: %+v", calls)
	}
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	if g := r.expect(t, r.route, "the direct route"); g.key != "route-key" {
		t.Fatalf("initial direct route request = %+v, want the direct route key", g)
	}
	hand, _ := json.Marshal(map[string]any{
		"upstream": "http://127.0.0.1:1", "key": "gw-key",
		"tiers": map[string]string{"sonnet": "leased-sonnet"},
		"id":    "h-gw", "edge": os.Getpid(), "edge_started": "direct-edge-start",
		"daemon": true, "model": "leased-model",
	})
	write(t, filepath.Join(r.bridge, "switch-gw.json"), hand)
	r.word(t, "gw")
	r.post(t, msgs, "s1", "", "sonnet", "x")
	g := r.expect(t, r.other, "the leased gateway")
	if g.key != "gw-key" || g.body["model"] != "leased-sonnet" {
		t.Fatalf("leased gateway request = %+v, want key gw-key and leased-sonnet", g)
	}
	if got := heldProfiles(t, r.bridge, os.Getpid()); got["gw"] != "h-gw" {
		t.Fatalf("held profiles = %v, want gw h-gw", got)
	}
	mu.Lock()
	gotCalls := append([]leaseCall(nil), calls...)
	l := tookLease
	mu.Unlock()
	if len(gotCalls) != 1 || gotCalls[0].profile != "gw" || gotCalls[0].model != "leased-model" {
		t.Fatalf("lease calls = %+v, want one for gw/leased-model", gotCalls)
	}
	if l == nil || l.Dead() {
		t.Fatalf("leased endpoint's lease = %v, want a live lease", l)
	}
	r.word(t, "route")
	r.post(t, msgs, "s1", "", "claude-opus-5-5", "x")
	if g := r.expect(t, r.route, "the direct route after switching back"); g.key != "route-key" {
		t.Fatalf("route after switching back = %+v, want the direct route key", g)
	}
	r.quiet(t, r.other, "the leased gateway after switching back")
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("switching back acquired another lease: %+v", calls)
	}
}

func TestAcquireRouteLeaseWithoutCapability(t *testing.T) {
	e := NewEdge(&Edge{})
	upstream, err := e.AcquireRouteLease()
	if err != nil || upstream != "" {
		t.Fatalf("AcquireRouteLease without capability = (%q, %v), want empty and nil", upstream, err)
	}
	if _, _, err := e.handoffs.acquireLease(context.Background(), "gw", "m"); err == nil || !strings.Contains(err.Error(), "no daemon lease capability") {
		t.Fatalf("acquireLease without capability error = %v", err)
	}
	e = NewEdge(&Edge{Daemon: &DaemonConfig{Core: "core"}})
	e.Daemon = nil
	if _, _, err := e.handoffs.acquireLease(context.Background(), "gw", "m"); err == nil || !strings.Contains(err.Error(), "no daemon lease capability") {
		t.Fatalf("acquireLease after losing daemon config error = %v", err)
	}
}

func TestDaemonHandoffWithoutLeaseCapability(t *testing.T) {
	daemonHandoff := func(id string, parent int, started string) []byte {
		b, _ := json.Marshal(map[string]any{
			"upstream": "http://127.0.0.1:1", "key": "gw-key", "tiers": map[string]string{},
			"id": id, "edge": parent, "edge_started": started,
			"daemon": true, "model": "leased-model",
		})
		return b
	}
	t.Run("no_prior_held", func(t *testing.T) {
		e, bridge := proxyOf(t, 502, "start-502")
		var log syncBuf
		e.Log = &log
		write(t, filepath.Join(bridge, "switch-gw.json"), daemonHandoff("h-gw", 502, "start-502"))
		e.handoffs.take(e, "gw")
		if !strings.Contains(log.String(), "handoff gw:") || !strings.Contains(log.String(), "no daemon lease capability") {
			t.Fatalf("handoff did not log a normal lease error: %q", log.String())
		}
		if _, err := os.Stat(filepath.Join(bridge, "held.502.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed handoff published held evidence: %v", err)
		}
		if _, ok := e.lookup("gw"); ok {
			t.Fatal("failed handoff recorded an endpoint")
		}
		none(t, bridge, "switch-*")
	})
	t.Run("existing_held_untouched", func(t *testing.T) {
		e, bridge := proxyOf(t, 503, "start-503")
		var log syncBuf
		e.Log = &log
		write(t, filepath.Join(bridge, "switch-ok.json"), handoff("http://127.0.0.1:60211", "ok-key", "h-ok", 503, "start-503"))
		e.handoffs.take(e, "ok")
		write(t, filepath.Join(bridge, "switch-gw.json"), daemonHandoff("h-gw", 503, "start-503"))
		e.handoffs.take(e, "gw")
		if !strings.Contains(log.String(), "handoff gw:") || !strings.Contains(log.String(), "no daemon lease capability") {
			t.Fatalf("handoff did not log a normal lease error: %q", log.String())
		}
		got := heldProfiles(t, bridge, 503)
		if got["ok"] != "h-ok" {
			t.Fatalf("existing held profile lost: %v", got)
		}
		if _, ok := got["gw"]; ok {
			t.Fatalf("failed handoff was published as held: %v", got)
		}
		if _, ok := e.lookup("gw"); ok {
			t.Fatal("failed handoff recorded an endpoint")
		}
	})
}

type edgeRequest struct {
	key, model, path string
}

func TestEdgeMainDirectRouteStartsWithoutLeasing(t *testing.T) {
	if os.Getenv("EDGE_DIRECT_NO_LEASE_PROCESS") == "1" {
		os.Exit(EdgeMain(strings.Split(os.Getenv("EDGE_DIRECT_NO_LEASE_ARGS"), " "), "", os.Stdout, os.Stderr))
	}
	isolateEdgeMainEnv(t)
	directCh := make(chan edgeRequest, 4)
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		model, _ := body["model"].(string)
		directCh <- edgeRequest{key: r.Header.Get("X-Api-Key"), model: model, path: r.URL.Path}
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(direct.Close)

	state := t.TempDir()
	core := filepath.Join(state, "fake-core")
	marker := filepath.Join(state, "daemon-started")
	script := "#!/bin/sh\necho started >> \"" + marker + "\"\nexit 1\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(state, "route-key")
	if err := os.WriteFile(keyFile, []byte("route-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	started, _ := ProcStarted(os.Getpid())
	args := "--listen 127.0.0.1:0 --ca-dir " + filepath.Join(state, "ca")
	cmd := exec.Command(os.Args[0], "-test.run=^TestEdgeMainDirectRouteStartsWithoutLeasing$")
	cmd.Env = cleanEdgeEnv(os.Environ(),
		"EDGE_DIRECT_NO_LEASE_PROCESS=1",
		"EDGE_DIRECT_NO_LEASE_ARGS="+args,
		"RC_UPSTREAM="+direct.URL,
		"RC_KEY_FILE="+keyFile,
		"RC_PARENT_PID="+itoa(os.Getpid()),
		"RC_PARENT_STARTED="+started,
		"RC_INFERENCE="+filepath.Join(state, "inference"),
		"RC_ROUTE_PROFILE=direct",
		"RC_ROUTE_MODEL=direct-model",
		"RC_TIERS={}",
		"RC_DAEMON_CORE="+core,
		"RC_DAEMON_STATE="+state,
		"RC_DAEMON_PROFILES="+filepath.Join(state, "profiles"),
		"RC_LOG="+filepath.Join(state, "edge.log"),
	)
	var out, errs syncBuf
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var exitErr error
	go func() { exitErr = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	})

	var port string
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-exited:
			t.Fatalf("direct edge exited before ready: %v (stdout %q, stderr %q)", exitErr, out.String(), errs.String())
		default:
		}
		_, rest, ok := strings.Cut(out.String(), "READY pid="+itoa(cmd.Process.Pid)+" port=")
		if ok {
			if p, _, ok := strings.Cut(rest, "\n"); ok && p != "" {
				port = p
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for direct edge ready (stdout %q, stderr %q)", out.String(), errs.String())
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("direct edge started the daemon for its initial route: %v", err)
	}
	if strings.Contains(out.String(), "UPSTREAM ") {
		t.Fatalf("direct edge reported a leased upstream: %q", out.String())
	}
	if _, err := os.Stat(keyFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("direct edge did not consume the route key: %v", err)
	}
	pem, err := os.ReadFile(filepath.Join(state, "ca", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("edge CA did not parse")
	}
	proxyURL, _ := url.Parse("http://127.0.0.1:" + port)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(proxyURL),
		TLSClientConfig:   &tls.Config{RootCAs: pool},
		DisableKeepAlives: true,
	}}
	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`
	req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ACCOUNT-SECRET")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("post through direct edge: %v (stderr %q)", err, errs.String())
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("direct edge answered %d", resp.StatusCode)
	}
	select {
	case g := <-directCh:
		if g.key != "route-key" || g.model != "claude-opus-5-5" || g.path != "/v1/messages" {
			t.Fatalf("direct upstream request = %+v", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("direct upstream received no request (stderr %q)", errs.String())
	}
}

func TestEdgeMainDirectRouteRequiresUpstreamWithDaemonCapability(t *testing.T) {
	isolateEdgeMainEnv(t)
	state := t.TempDir()
	core := filepath.Join(state, "fake-core")
	marker := filepath.Join(state, "daemon-started")
	script := "#!/bin/sh\necho started >> \"" + marker + "\"\nexit 1\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(state, "route-key")
	if err := os.WriteFile(keyFile, []byte("sk"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RC_DAEMON_LEASE", "")
	t.Setenv("RC_DAEMON_CORE", core)
	t.Setenv("RC_DAEMON_STATE", state)
	t.Setenv("RC_DAEMON_PROFILES", filepath.Join(state, "profiles"))
	t.Setenv("RC_UPSTREAM", "")
	t.Setenv("RC_KEY_FILE", keyFile)
	var errs syncBuf
	if code := EdgeMain([]string{"--listen", "127.0.0.1:0"}, "", io.Discard, &errs); code != 1 {
		t.Fatalf("EdgeMain exit = %d, want 1; stderr %q", code, errs.String())
	}
	if !strings.Contains(errs.String(), "RC_UPSTREAM is not a URL") {
		t.Fatalf("EdgeMain error = %q, want the direct upstream refusal", errs.String())
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("direct route without RC_UPSTREAM leased from the daemon: %v", err)
	}
}

func TestEdgeMainLeaseFlagRequiresDaemonCapability(t *testing.T) {
	isolateEdgeMainEnv(t)
	state := t.TempDir()
	keyFile := filepath.Join(state, "route-key")
	if err := os.WriteFile(keyFile, []byte("sk"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RC_DAEMON_LEASE", "1")
	t.Setenv("RC_DAEMON_CORE", "")
	t.Setenv("RC_UPSTREAM", "http://127.0.0.1:9")
	t.Setenv("RC_KEY_FILE", keyFile)
	var errs syncBuf
	if code := EdgeMain([]string{"--listen", "127.0.0.1:0"}, "", io.Discard, &errs); code != 1 {
		t.Fatalf("EdgeMain exit = %d, want 1; stderr %q", code, errs.String())
	}
	if !strings.Contains(errs.String(), "RC_DAEMON_LEASE requires RC_DAEMON_CORE") {
		t.Fatalf("EdgeMain error = %q, want the missing capability refusal", errs.String())
	}
	if _, err := os.Stat(keyFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key file stayed after a refused start: %v", err)
	}
}

func TestEdgeStopCancelsInFlightHandoffLease(t *testing.T) {
	state, err := os.MkdirTemp("", "edges")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	sock := daemonclient.DaemonSocketPath(state)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	inLease := make(chan struct{})
	releaseLease := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(daemonclient.DaemonHealth{PID: os.Getpid(), Supervised: true})
	})
	mux.HandleFunc("/lease", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-inLease:
		default:
			close(inLease)
		}
		select {
		case <-releaseLease:
		case <-r.Context().Done():
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(releaseLease)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			_ = srv.Close()
		}
		_ = ln.Close()
	})

	bridgeDir := t.TempDir()
	e := NewEdge(&Edge{
		Inference:     filepath.Join(bridgeDir, "inference"),
		Parent:        os.Getpid(),
		ParentStarted: "edge-stop-cancel",
		Daemon: &DaemonConfig{
			Core:         "/nonexistent/core",
			StateDir:     state,
			Profiles:     filepath.Join(state, "profiles"),
			RouteProfile: "gw",
		},
	})
	hand, _ := json.Marshal(map[string]any{
		"upstream": "http://127.0.0.1:1", "key": "gw-secret-key",
		"id": "h-cancel", "edge": os.Getpid(), "edge_started": "edge-stop-cancel",
		"daemon": true, "model": "m1",
	})
	write(t, filepath.Join(bridgeDir, "switch-gw.json"), hand)

	takeDone := make(chan struct{})
	go func() {
		e.handoffs.take(e, "gw")
		close(takeDone)
	}()
	select {
	case <-inLease:
	case <-time.After(3 * time.Second):
		t.Fatal("Edge.Take did not reach blocked daemon /lease")
	}

	stopDone := make(chan struct{})
	go func() {
		e.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Edge.Stop blocked waiting on in-flight handoff daemon lease")
	}
	select {
	case <-takeDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Edge.Take did not return after Edge.Stop canceled lease")
	}
	taken, _ := filepath.Glob(filepath.Join(bridgeDir, "taken.*"))
	if len(taken) != 0 {
		t.Fatalf("taken.* key files left behind after Stop: %v", taken)
	}
}

func TestEdgeMainLeaseFlagLeasesFromDaemon(t *testing.T) {
	isolateEdgeMainEnv(t)
	state := t.TempDir()
	core := filepath.Join(state, "fake-core")
	marker := filepath.Join(state, "daemon-started")
	script := "#!/bin/sh\necho started >> \"" + marker + "\"\nexit 1\n"
	if err := os.WriteFile(core, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "profiles"), 0o700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(state, "route-key")
	if err := os.WriteFile(keyFile, []byte("sk"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RC_DAEMON_LEASE", "1")
	t.Setenv("RC_DAEMON_CORE", core)
	t.Setenv("RC_DAEMON_STATE", state)
	t.Setenv("RC_DAEMON_PROFILES", filepath.Join(state, "profiles"))
	t.Setenv("RC_ROUTE_PROFILE", "next")
	t.Setenv("RC_ROUTE_MODEL", "leased-model")
	t.Setenv("RC_UPSTREAM", "")
	t.Setenv("RC_KEY_FILE", keyFile)
	var errs syncBuf
	if code := EdgeMain([]string{"--listen", "127.0.0.1:0", "--ca-dir", filepath.Join(state, "ca")}, "", io.Discard, &errs); code != 1 {
		t.Fatalf("EdgeMain exit = %d, want 1; stderr %q", code, errs.String())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("lease flag did not ask the daemon for an initial lease: %v (stderr %q)", err, errs.String())
	}
	if !strings.Contains(errs.String(), "daemon lease") {
		t.Fatalf("EdgeMain error = %q, want a daemon lease failure", errs.String())
	}
}
