package rc

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/daemonclient"

	"github.com/akleizor/ccmorph/agentproxy"
)

func shortLauncherSession(t *testing.T) *launcherSession {
	t.Helper()
	state, err := os.MkdirTemp("", "rcs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	t.Setenv("CCMORPH_STATE_DIR", state)
	rt, err := nativeRuntime("", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	env := NewEnvSession(rt)
	bridge := agentproxy.BridgeDir(rt.StateRoot())
	if err := os.MkdirAll(bridge, PrivateDirMode); err != nil {
		t.Fatal(err)
	}
	return &launcherSession{rt: rt, env: env, bridge: bridge}
}

// TestLeaseEdgeHelper is the fake edge-proxy process for the launcher lease
// environment tests. It records its RC_ environment, consumes the route key,
// writes a placeholder CA, answers readiness on an ephemeral listener and
// waits for SIGTERM.
func TestLeaseEdgeHelper(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 == len(os.Args) {
		return
	}
	args := os.Args[i+1:]
	if len(args) == 0 || args[0] != "edge-proxy" {
		os.Exit(2)
	}
	fs := flag.NewFlagSet("edge-proxy", flag.ContinueOnError)
	listen := fs.String("listen", "", "")
	caDir := fs.String("ca-dir", "", "")
	if fs.Parse(args[1:]) != nil || *listen == "" || *caDir == "" {
		os.Exit(2)
	}
	dumpPath := os.Getenv("LEASE_EDGE_DUMP")
	if dumpPath == "" {
		fmt.Fprintln(os.Stderr, "missing LEASE_EDGE_DUMP")
		os.Exit(2)
	}
	if os.Getenv("RC_DAEMON_LEASE") == "1" {
		if os.Getenv("RC_UPSTREAM") != "" {
			fmt.Fprintln(os.Stderr, "lease mode received RC_UPSTREAM")
			os.Exit(3)
		}
	} else if os.Getenv("RC_UPSTREAM") == "" {
		fmt.Fprintln(os.Stderr, "direct mode missing RC_UPSTREAM")
		os.Exit(3)
	}
	keyFile := os.Getenv("RC_KEY_FILE")
	if keyFile != "" {
		if _, err := os.ReadFile(keyFile); err != nil {
			fmt.Fprintf(os.Stderr, "read key: %v\n", err)
			os.Exit(4)
		}
		if err := os.Remove(keyFile); err != nil {
			fmt.Fprintf(os.Stderr, "remove key: %v\n", err)
			os.Exit(4)
		}
	}
	var envLines []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "RC_") || strings.HasPrefix(k, "LEASE_EDGE_") {
			envLines = append(envLines, kv)
		}
	}
	sort.Strings(envLines)
	if err := os.WriteFile(dumpPath, []byte(strings.Join(envLines, "\n")+"\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "dump env: %v\n", err)
		os.Exit(4)
	}
	if err := os.MkdirAll(*caDir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir ca: %v\n", err)
		os.Exit(4)
	}
	if err := os.WriteFile(filepath.Join(*caDir, "ca.pem"), []byte("fake-ca"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write ca: %v\n", err)
		os.Exit(4)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		os.Exit(5)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	fmt.Fprintf(os.Stdout, "READY pid=%d port=%d\n", os.Getpid(), port)
	if os.Getenv("RC_DAEMON_LEASE") == "1" {
		fmt.Fprintf(os.Stdout, "UPSTREAM %s\n", os.Getenv("LEASE_EDGE_UPSTREAM"))
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	_ = ln.Close()
	os.Exit(0)
}

func readLeaseEdgeEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.HasPrefix(k, "RC_") {
			got[k] = v
		}
	}
	return got
}

func launcherLeaseEdgeCore(t *testing.T, s *launcherSession) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		bin = os.Args[0]
	}
	t.Setenv("LEASE_EDGE_TEST_BIN", bin)
	core := writeAdapterTestCore(t, `exec "$LEASE_EDGE_TEST_BIN" -test.run '^TestLeaseEdgeHelper$' -- "$@"`)
	s.rt.CorePath = core
	return core
}

func TestNativeDirectEdgePassesDaemonCapabilityWithoutLeasing(t *testing.T) {
	s := shortLauncherSession(t)
	state := s.rt.StateRoot()
	direct := launcherTestListener(t)
	core := launcherLeaseEdgeCore(t, s)
	dump := filepath.Join(state, "edge-env.txt")
	t.Setenv("LEASE_EDGE_DUMP", dump)
	t.Setenv("RC_DAEMON_LEASE", "1")
	for _, p := range []struct{ name, body string }{
		{"shared", "type=provider\nprovider=agy\nmodel=direct-model\n"},
		{"next", "type=apikey\napi_key=test-key\nmodel=gateway-model\n"},
	} {
		launcherWriteFile(t, filepath.Join(state, p.name+".conf"), p.body, PrivateFileMode)
	}
	s.env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		switch args[0] {
		case "_route_env":
			return CoreResult{Stdout: "ANTHROPIC_API_KEY=" + launcherEndpointKey + "\nANTHROPIC_BASE_URL=http://" + direct.Addr().String() + "\nANTHROPIC_DEFAULT_SONNET_MODEL=test-sonnet\n"}, nil
		case "_backend_env":
			return CoreResult{Stdout: "ANTHROPIC_API_KEY\nANTHROPIC_BASE_URL\n"}, nil
		case "cli":
			if len(args) == 4 && args[1] == "get" {
				return CoreResult{Stdout: `{"tiers":{"sonnet":"test-sonnet"}}`}, nil
			}
		}
		return CoreResult{}, fmt.Errorf("unhandled core call: %q", args)
	}
	rec, proxy, err := s.ownEdge(t.Context(), LauncherArgs{Route: "shared", RouteModels: true}, nil, 0)
	if err != nil {
		t.Fatalf("own direct edge: %v (env %v)", err, readLeaseEdgeEnvOptional(dump))
	}
	t.Cleanup(proxy.stop)
	if want := "http://" + direct.Addr().String(); rec.Upstream.Value != want {
		t.Fatalf("direct edge upstream = %q, want %q", rec.Upstream.Value, want)
	}
	got := readLeaseEdgeEnv(t, dump)
	wants := map[string]string{
		"RC_DAEMON_CORE":     core,
		"RC_DAEMON_STATE":    state,
		"RC_DAEMON_PROFILES": filepath.Join(state, "profiles"),
		"RC_ROUTE_MODEL":     "direct-model",
		"RC_ROUTE_PROFILE":   "shared",
		"RC_UPSTREAM":        "http://" + direct.Addr().String(),
	}
	for k, want := range wants {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if got["RC_DAEMON_LEASE"] == "1" {
		t.Errorf("direct edge inherited the lease selector: %q", got["RC_DAEMON_LEASE"])
	}
}

func readLeaseEdgeEnvOptional(path string) map[string]string {
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string]string{"dump-error": err.Error()}
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.HasPrefix(k, "RC_") {
			got[k] = v
		}
	}
	return got
}

func TestEdgeDaemonEnvSelectsInitialLease(t *testing.T) {
	s := shortLauncherSession(t)
	state := s.rt.StateRoot()
	for _, leaseRoute := range []bool{false, true} {
		env := map[string]string{
			"RC_DAEMON_CORE":     "old-core",
			"RC_DAEMON_STATE":    "old-state",
			"RC_DAEMON_PROFILES": "old-profiles",
			"RC_ROUTE_MODEL":     "old-model",
			"RC_DAEMON_LEASE":    "0",
		}
		s.edgeDaemonEnv(env, "route-model", leaseRoute)
		wants := map[string]string{
			"RC_DAEMON_CORE":     s.rt.CorePath,
			"RC_DAEMON_STATE":    state,
			"RC_DAEMON_PROFILES": filepath.Join(state, "profiles"),
			"RC_ROUTE_MODEL":     "route-model",
		}
		for k, want := range wants {
			if env[k] != want {
				t.Errorf("leaseRoute=%v: %s = %q, want %q", leaseRoute, k, env[k], want)
			}
		}
		if leaseRoute && env["RC_DAEMON_LEASE"] != "1" {
			t.Errorf("leaseRoute=true: RC_DAEMON_LEASE = %q, want 1", env["RC_DAEMON_LEASE"])
		}
		if !leaseRoute {
			if v, ok := env["RC_DAEMON_LEASE"]; ok {
				t.Errorf("leaseRoute=false: RC_DAEMON_LEASE stayed %q", v)
			}
		}
	}
}

func TestStartProxyLeasesUpstreamOnlyWithLeaseFlag(t *testing.T) {
	s := shortLauncherSession(t)
	state := s.rt.StateRoot()
	core := launcherLeaseEdgeCore(t, s)
	dump := filepath.Join(state, "edge-env.txt")
	const leased = "http://127.0.0.1:61234"
	env := map[string]string{
		"LEASE_EDGE_TEST_BIN": os.Getenv("LEASE_EDGE_TEST_BIN"),
		"LEASE_EDGE_DUMP":     dump,
		"LEASE_EDGE_UPSTREAM": leased,
		"RC_DAEMON_CORE":      core,
		"RC_DAEMON_STATE":     state,
		"RC_DAEMON_PROFILES":  filepath.Join(state, "profiles"),
		"RC_DAEMON_LEASE":     "1",
		"RC_ROUTE_MODEL":      "gateway-model",
	}
	rec, proxy, err := s.startProxy(t.Context(), LauncherArgs{Route: "next"}, 0, "http://127.0.0.1:1", launcherEndpointKey, "", env, nil, nil)
	if err != nil {
		t.Fatalf("start leased proxy: %v", err)
	}
	t.Cleanup(proxy.stop)
	if rec.Upstream.Value != leased {
		t.Fatalf("proxy reported upstream = %q, want leased %q", rec.Upstream.Value, leased)
	}
	got := readLeaseEdgeEnv(t, dump)
	if got["RC_DAEMON_LEASE"] != "1" {
		t.Fatalf("RC_DAEMON_LEASE = %q, want 1", got["RC_DAEMON_LEASE"])
	}
	if v, ok := got["RC_UPSTREAM"]; ok {
		t.Fatalf("leased proxy also received RC_UPSTREAM=%q", v)
	}
}

func startBlockedLeaseDaemon(t *testing.T, stateDir string) <-chan struct{} {
	t.Helper()
	sock := daemonclient.DaemonSocketPath(stateDir)
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	inLease := make(chan struct{})
	release := make(chan struct{})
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
		case <-release:
		case <-r.Context().Done():
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			_ = srv.Close()
		}
		_ = ln.Close()
	})
	return inLease
}

func setupGatewayCancelSession(t *testing.T) (*launcherSession, <-chan struct{}) {
	t.Helper()
	s := shortLauncherSession(t)
	state := s.rt.StateRoot()
	launcherWriteFile(t, filepath.Join(state, "gw.conf"), "type=apikey\nbase_url=https://gw.invalid\napi_key=sk-gw\nmodel=m1\n", PrivateFileMode)
	s.env.Runner = func(_ context.Context, _, _ string, args []string, _ []string) (CoreResult, error) {
		switch args[0] {
		case "_route_env":
			return CoreResult{Stdout: "ANTHROPIC_API_KEY=" + launcherEndpointKey + "\nANTHROPIC_BASE_URL=https://gw.invalid\n"}, nil
		case "_backend_env":
			return CoreResult{Stdout: "ANTHROPIC_API_KEY\nANTHROPIC_BASE_URL\n"}, nil
		}
		return CoreResult{}, fmt.Errorf("unhandled core call: %q", args)
	}
	return s, startBlockedLeaseDaemon(t, state)
}

func TestOwnEdgeAndBuildHandoffCancelBlockedLease(t *testing.T) {
	t.Run("ownEdge", func(t *testing.T) {
		s, inLease := setupGatewayCancelSession(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, _, err := s.ownEdge(ctx, LauncherArgs{Route: "gw"}, nil, 0)
			done <- err
		}()
		select {
		case <-inLease:
		case err := <-done:
			t.Fatalf("ownEdge returned early before /lease: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("ownEdge did not reach blocked daemon /lease")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ownEdge err = %v, want context.Canceled", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("ownEdge did not abort promptly on context cancel")
		}
	})

	t.Run("buildHandoffRecord", func(t *testing.T) {
		s, inLease := setupGatewayCancelSession(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, lease, err := s.buildHandoffRecord(ctx, "gw", "m1", os.Getpid(), "started")
			if lease != nil {
				lease.Close()
			}
			done <- err
		}()
		select {
		case <-inLease:
		case err := <-done:
			t.Fatalf("buildHandoffRecord returned early before /lease: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("buildHandoffRecord did not reach blocked daemon /lease")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("buildHandoffRecord err = %v, want context.Canceled", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("buildHandoffRecord did not abort promptly on context cancel")
		}
	})
}

func TestSweepOrphansAndCommitSwitchCancelOnHeldSwitchLock(t *testing.T) {
	s := shortLauncherSession(t)
	unlock, err := SwitchLock(context.Background(), s.bridge)
	if err != nil {
		t.Fatalf("SwitchLock holder: %v", err)
	}
	defer unlock()

	t.Run("sweepOrphans", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.sweepOrphans(ctx) }()
		time.Sleep(40 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("sweepOrphans err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("sweepOrphans did not abort when .switch.lock was held")
		}
	})

	t.Run("commitSwitch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- s.commitSwitch(ctx, LauncherArgs{Route: "acct"}, "acct", agentproxy.InferencePath(s.bridge), "account", nil, nil, switchHandoffs{})
		}()
		time.Sleep(40 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("commitSwitch err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("commitSwitch did not abort when .switch.lock was held")
		}
	})
}
