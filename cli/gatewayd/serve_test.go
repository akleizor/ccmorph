package gatewayd

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/proc"
)

func startServeCase(t *testing.T, cfg ServerConfig, args ...string) (string, func(), func(int)) {
	t.Helper()
	pr, pw := io.Pipe()
	var stderr lockedBuf
	stop, done := make(chan struct{}), make(chan struct{})
	shutdown := sync.OnceFunc(func() { close(stop) })
	var code int
	go func() {
		defer close(done)
		defer pw.Close()
		code = serveIO(cfg, args, pw, &stderr, stop)
	}()
	t.Cleanup(func() { shutdown(); pr.Close(); <-done })
	line, err := bufio.NewReader(pr).ReadString('\n')
	_, addr, _ := strings.Cut(strings.TrimSpace(line), "addr=")
	if err != nil || !strings.HasPrefix(line, "READY pid=") || addr == "" {
		t.Fatalf("invalid READY: %q (%v), stderr: %s", line, err, stderr.String())
	}
	return addr, shutdown, func(want int) {
		t.Helper()
		// serveIO tears down in layers: the gateway's HTTP shutdown and its
		// in-flight wait each get a shutdown timeout, and the daemon's control
		// server gets daemonShutdownTimeout of its own. A wait budget equal to a
		// single bound turns a healthy bounded shutdown that drains a connection
		// at the deadline into a false "serve exit" hang under load.
		waitTestDone(t, done, 3*daemonShutdownTimeout, "serve exit")
		if code != want {
			t.Fatalf("serve exit = %d, want %d; stderr: %s", code, want, stderr.String())
		}
	}
}

func TestServeReloadAndPortConflict(t *testing.T) {
	state, profiles := testGatewayDirs(t)
	token := filepath.Join(state, "gateway.token")
	writeServeFile(t, token, "gateway-token\n", 0o600)
	var auth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer upstream.Close()
	u, err := url.Parse(upstream.URL)
	testNoError(t, err)
	cfg := ServerConfig{StateDir: state, ProfileDirs: profiles, AnthropicBase: u, coreID: "0.6.72|1000|aaaa1111"}
	write := func(tok string) string { return writeGatewayConf(t, state, "tokprof", "type=token\ntoken="+tok+"\n") }
	conf := write("token-before")
	addr, stop, wait := startServeCase(t, cfg, "--token-file", token)
	call := func(status int, bearer string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/p/tokprof/v1/messages", strings.NewReader(`{"model":"example"}`))
		testNoError(t, err)
		req.Header.Set("Authorization", "Bearer gateway-token")
		resp, err := http.DefaultClient.Do(req)
		testNoError(t, err)
		resp.Body.Close()
		if resp.StatusCode != status || bearer != "" && auth.Load() != "Bearer "+bearer {
			t.Fatalf("gateway status/auth = %d/%v, want %d/%s", resp.StatusCode, auth.Load(), status, bearer)
		}
	}
	call(200, "token-before")
	expectHealthy := func() {
		t.Helper()
		health, err := daemonclient.ProbeDaemonHealth(daemonclient.DaemonSocketPath(state))
		testNoError(t, err)
		if health.Binary != cfg.coreID || health.Draining {
			t.Fatalf("unexpected daemon health: %+v", health)
		}
	}
	expectHealthy()
	rival := cfg
	rival.coreID = "0.6.73|2000|bbbb2222"
	if rc := serveIO(rival, []string{"--listen", addr, "--token-file", token}, io.Discard, io.Discard, nil); rc == 0 {
		t.Fatal("second gateway took the occupied port")
	}
	expectHealthy()
	write("token-after-reload")
	call(200, "token-after-reload")
	testNoError(t, os.Remove(conf))
	call(404, "")
	stop()
	wait(0)
}

func TestServeExitsWhenDaemonDone(t *testing.T) {
	state, profiles := testGatewayDirs(t)
	addr, _, wait := startServeCase(t, ServerConfig{StateDir: state, ProfileDirs: profiles, CoreVersion: testCoreVersion}, "--no-auth")
	testNoError(t, daemonclient.SendDaemonDrain(daemonclient.DaemonSocketPath(state)))
	wait(1)
	if conn, err := net.DialTimeout("tcp", addr, daemonShutdownTimeout); err == nil {
		conn.Close()
		t.Fatal("gateway still listening after daemon drain")
	}
}

func TestServeArgs(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.token")
	writeServeFile(t, empty, "  \n", 0o600)
	for _, tc := range []struct {
		flag, arg, msg string
		code           int
	}{
		{"--bogus", "", "flag provided", 2},
		{"extra", "", "unexpected argument", 2},
		{"--parent-pid", "-1", "must be non-negative", 2},
		{"--token-file", empty + "-missing", "read --token-file", 1},
		{"--token-file", empty, "--token-file is empty", 1},
		{"--profiles", "../bad", "invalid profile name", 2},
		{"--profiles", " , , ", "named no profiles", 2},
	} {
		args := []string{tc.flag}
		if tc.arg != "" {
			args = append(args, tc.arg)
		}
		var stderr bytes.Buffer
		if code := ServeIO("", "", "", testCoreVersion, args, io.Discard, &stderr, nil); code != tc.code || !strings.Contains(stderr.String(), tc.msg) {
			t.Errorf("%v: exit %d, stderr %q; want %d and %q", args, code, &stderr, tc.code, tc.msg)
		}
	}
}

func TestServeStopsWithParent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	parent := exec.CommandContext(ctx, "sleep", "60")
	testNoError(t, parent.Start())
	defer func() {
		if parent.ProcessState == nil {
			cancel()
			_ = parent.Wait()
		}
	}()
	state, profiles := testGatewayDirs(t)
	_, _, wait := startServeCase(t, ServerConfig{StateDir: state, ProfileDirs: profiles}, "--no-auth", "--profiles", "gw, ,other", "--parent-pid", strconv.Itoa(parent.Process.Pid))
	testNoError(t, parent.Process.Kill())
	_ = parent.Wait()
	wait(0)
}

func TestParentWatchRejectsInvalidIdentity(t *testing.T) {
	check := func(t *testing.T, pid int, token func(int) (string, bool)) {
		synctest.Test(t, func(t *testing.T) {
			stop := make(chan struct{})
			defer close(stop)
			gone := watchParentPIDWithStart(pid, stop, token)
			synctest.Wait()
			select {
			case <-gone:
			default:
				t.Fatal("watcher accepted the wrong parent identity")
			}
		})
	}
	t.Run("inaccessible PID 1", func(t *testing.T) {
		if proc.Probe(1) == proc.Alive {
			t.Skip("PID 1 is signalable")
		}
		check(t, 1, proc.StartToken)
	})
	t.Run("reused PID", func(t *testing.T) {
		token := "original"
		check(t, os.Getpid(), func(int) (string, bool) {
			captured := token
			token = "reused"
			return captured, true
		})
	})
}

func TestProviderStreamKeepsBridgeThroughConfReload(t *testing.T) {
	state, bin, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	testNoError(t, os.MkdirAll(filepath.Join(state, "auth", "prov"), 0o700))
	writeGatewayConf(t, state, "prov", "type=provider\nprovider=antigravity\n")
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "bridge-key" {
			t.Error("request missing bridge key")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-finish:
			fmt.Fprint(w, "event: message_stop\ndata: {}\n\n")
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	_, port, err := net.SplitHostPort(upstream.Listener.Addr().String())
	testNoError(t, err)
	core := filepath.Join(bin, "ccmorph")
	writeServeFile(t, core, fmt.Sprintf("#!/bin/sh\n[ \"$1\" = --internal ] && [ \"$2\" = util ] && [ \"$3\" = bridge-start ] || exit 1\nprintf 'PID=%%s\\nPORT=%%s\\nKEY=bridge-key\\nTMPDIR=%%s\\n' %d %s '%s'\n", os.Getpid(), port, tmp), 0o700)
	writeServeFile(t, filepath.Join(bin, "cliproxyapi"), "#!/bin/sh\n", 0o700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ds := NewServer(ServerConfig{StateDir: state, Core: core})
	defer ds.Close()
	released := make(chan struct{})
	gw, err := agentproxy.StartGateway(agentproxy.GatewayOptions{AllowUnauthenticated: true, Resolve: func(p agentproxy.Pick) (agentproxy.Target, error) {
		target, err := ds.resolveTarget(p)
		if err == nil {
			release := target.Release
			target.Release = func() { release(); close(released) }
		}
		return target, err
	}})
	testNoError(t, err)
	defer gw.Close()
	ctx, cancel := context.WithTimeout(t.Context(), daemonShutdownTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+gw.Addr()+"/p/prov/v1/messages", strings.NewReader(`{"model":"example","stream":true}`))
	testNoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	testNoError(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || bridge.BridgeHoldersFree(tmp) {
		t.Fatalf("stream started without live hold: %s", resp.Status)
	}
	writeGatewayConf(t, state, "prov", "type=token\ntoken=replacement-token\n")
	next, err := ds.resolveTarget(agentproxy.Pick{Word: "prov"})
	testNoError(t, err)
	next.Release()
	if next.OAuth != "replacement-token" || bridge.BridgeHoldersFree(tmp) {
		t.Fatal("profile reload lost the new credentials or the stream hold")
	}
	ds.Close()
	if bridge.BridgeHoldersFree(tmp) {
		t.Fatal("server close released the active stream hold")
	}
	close(finish)
	if body, err := io.ReadAll(resp.Body); err != nil || !bytes.Contains(body, []byte("event: message_stop")) {
		t.Fatalf("stream did not finish: %q, %v", body, err)
	}
	waitTestDone(t, released, daemonShutdownTimeout, "stream target release")
	if !bridge.BridgeHoldersFree(tmp) {
		t.Fatal("stream completed without relinquishing the hold")
	}
}
