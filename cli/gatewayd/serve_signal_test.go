package gatewayd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *lockedBuf) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

func runServeSignalTestHelper(mode string) int {
	state, profiles := os.Getenv("CCMORPH_TEST_STATE"), os.Getenv("CCMORPH_TEST_PROFILES")
	switch mode {
	case "serve":
		return serveIO(ServerConfig{StateDir: state, ProfileDirs: profiles, Core: os.Getenv("CCMORPH_TEST_CORE"), CoreVersion: testCoreVersion, LogPath: os.Getenv("CCMORPH_TEST_BRIDGE_LOG")}, []string{"--no-auth"}, os.Stdout, os.Stderr, nil)
	case "daemon":
		return RunDaemon([]string{"--state-dir", state, "--profile-dirs", profiles}, testCoreVersion)
	case "bridge-start":
		for i, arg := range os.Args {
			if arg == "--" && i+4 < len(os.Args) && os.Args[i+1] == "--internal" && os.Args[i+2] == "util" && os.Args[i+3] == "bridge-start" {
				return bridge.NewBridgeStartVerb(bridge.GatewayHooks{})(os.Args[i+4:], os.Stdin, os.Stdout, os.Stderr)
			}
		}
	}
	return 2
}

const signalDriver = `#!/usr/bin/env python3
import faulthandler, http.server, os, signal, socket, sys, time
faulthandler.register(signal.SIGUSR1)
# HTTPServer.server_bind resolves 127.0.0.1 with socket.getfqdn, a reverse DNS
# lookup that stalls past this test's request budget on a macOS runner with no
# DNS; this fake never uses the name. util/bridge's fake carries the same line.
socket.getfqdn = lambda name='': name
port, pidfile, mode = int(sys.argv[1]), sys.argv[2], sys.argv[3]
if mode:
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
with open(pidfile + '.new', 'w') as f:
    f.write(str(os.getpid()))
os.replace(pidfile + '.new', pidfile)
if mode == 'never-ready':
    signal.pause()
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if mode == 'slow-ready':
            open(pidfile + '.probe', 'a').close()
            while not os.path.exists(pidfile + '.ready'):
                time.sleep(0.01)
        self.send_response(200)
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        self.wfile.write(b'{"data":[{"id":"demo-model"}]}')
    def log_message(self, *args): pass
server = http.server.HTTPServer(('127.0.0.1', port), Handler)
if port == 0:
    with open(pidfile + '.port', 'w') as f:
        f.write(str(server.server_address[1]))
server.serve_forever()
`

func writeServeFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	testNoError(t, os.WriteFile(path, []byte(body), mode))
}

func signalDriverFixture(t *testing.T, state, mode string) (core, tmp, pidFile string) {
	t.Helper()
	core, tmp, pidFile = filepath.Join(state, "ccmorph"), filepath.Join(state, "tmp"), filepath.Join(state, "bridge.pid")
	driver := filepath.Join(state, "driver")
	for _, dir := range []string{tmp, filepath.Join(state, "drivers"), filepath.Join(state, "auth", "sigprov")} {
		testNoError(t, os.MkdirAll(dir, 0o700))
	}
	writeServeFile(t, driver, signalDriver, 0o755)
	writeServeFile(t, core, "#!/bin/sh\nexec env CCMORPH_SERVE_SIG_HELPER=bridge-start TMPDIR="+paths.ShellQuote(tmp)+" "+paths.ShellQuote(os.Args[0])+" -- \"$@\"\n", 0o755)
	manifest := fmt.Sprintf(`{"schema_version":1,"provider":"sigprov","name":"SigProv","binary":%q,"uses_auth_dir":true,"start_args":["{{port}}",%q,%q,"{{tmp}}"]}`, driver, pidFile, mode)
	writeServeFile(t, filepath.Join(state, "drivers", "sigprov.json"), manifest, 0o600)
	writeGatewayConf(t, state, "sigprov", "type=provider\nprovider=sigprov\n")
	return
}

func startSignalChild(t *testing.T, cfg ServerConfig, mode string, stdout io.Writer) (int, func(), *lockedBuf) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "CCMORPH_SERVE_SIG_HELPER="+mode, "CCMORPH_TEST_STATE="+cfg.StateDir,
		"CCMORPH_TEST_PROFILES="+cfg.ProfileDirs, "CCMORPH_TEST_CORE="+cfg.Core, "CCMORPH_TEST_BRIDGE_LOG="+cfg.LogPath, "HOME="+cfg.StateDir)
	var stderr lockedBuf
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	testNoError(t, cmd.Start())
	done := make(chan struct{})
	var exit error
	go func() { exit = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	return cmd.Process.Pid, func() {
		t.Helper()
		waitTestDone(t, done, bridge.StopWaitBudget+daemonShutdownTimeout, "signal child exit")
		if exit != nil {
			t.Fatalf("%s child: %v (stderr: %s)", mode, exit, stderr.String())
		}
	}, &stderr
}

func waitServeCondition(t *testing.T, ctx context.Context, what string, ready func() bool) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		}
	}
}

func waitSignalDriver(t *testing.T, ctx context.Context, pidFile string) int {
	t.Helper()
	var pid int
	waitServeCondition(t, ctx, "driver PID", func() bool {
		raw, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return pid > 0
	})
	stamp, _ := proc.StartToken(pid)
	t.Cleanup(func() { proc.SignalIfSame(pid, stamp, syscall.SIGKILL) })
	return pid
}

func requireServeFilesGone(t *testing.T, files ...string) {
	t.Helper()
	for _, path := range files {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("runtime path %s survived shutdown: %v", path, err)
		}
	}
}

func requireBridgeScratchGone(t *testing.T, tmp string) {
	t.Helper()
	if scratch, err := filepath.Glob(filepath.Join(tmp, "ccmorph-bridge-*")); err != nil || len(scratch) > 0 {
		t.Errorf("bridge scratch after shutdown = %v, %v; want none", scratch, err)
	}
}

func TestServeSignalCleansUpProviderBridgeAndDaemonState(t *testing.T) {
	for _, target := range []struct {
		name string
		sign int
	}{{"pid", 1}, {"pgrp", -1}} {
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
			t.Run(target.name+"/"+sig.String(), func(t *testing.T) { t.Parallel(); serveSignalCase(t, target.sign, sig, "", false) })
		}
	}
	for _, tc := range []struct {
		name, mode string
		repeat     bool
	}{
		{"Audit20/never-ready", "never-ready", false}, {"Audit20/slow-ready", "slow-ready", false}, {"Audit21/repeated-SIGTERM", "never-ready", true},
	} {
		t.Run(tc.name, func(t *testing.T) { t.Parallel(); serveSignalCase(t, 1, syscall.SIGTERM, tc.mode, tc.repeat) })
	}
}

func serveSignalCase(t *testing.T, sign int, sig syscall.Signal, mode string, repeat bool) {
	state, profiles := testGatewayDirs(t)
	core, tmp, pidFile := signalDriverFixture(t, state, mode)
	bridgeLog := filepath.Join(state, "bridge.log")
	ctx, cancel := context.WithTimeout(t.Context(), bridge.StopWaitBudget+daemonShutdownTimeout)
	defer cancel()
	var stdout lockedBuf
	pid, wait, stderr := startSignalChild(t, ServerConfig{StateDir: state, ProfileDirs: profiles, Core: core, LogPath: bridgeLog}, "serve", &stdout)
	var addr string
	waitServeCondition(t, ctx, "gateway READY", func() bool {
		line := stdout.String()
		_, addr, _ = strings.Cut(strings.TrimSpace(line), "addr=")
		return strings.HasPrefix(line, "READY ") && strings.HasSuffix(line, "\n") && addr != ""
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/p/sigprov/v1/models", nil)
	testNoError(t, err)
	type driverResult struct {
		status int
		err    error
	}
	result := make(chan driverResult, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			result <- driverResult{err: err}
			return
		}
		resp.Body.Close()
		result <- driverResult{status: resp.StatusCode}
	}()
	if mode == "" {
		if res := <-result; res.status != http.StatusOK {
			t.Fatalf("driver request = %d (err: %v); stderr: %s; bridge log: %s", res.status, res.err, stderr, driverStack(pidFile, bridgeLog))
		}
	}
	driver := waitSignalDriver(t, ctx, pidFile)
	if mode == "slow-ready" {
		waitServeCondition(t, ctx, "driver readiness probe", func() bool { _, err := os.Stat(pidFile + ".probe"); return err == nil })
	}
	testNoError(t, syscall.Kill(sign*pid, sig))
	if mode == "slow-ready" || repeat {
		waitServeCondition(t, ctx, "gateway listener shutdown", func() bool {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err == nil {
				conn.Close()
			}
			return errors.Is(err, syscall.ECONNREFUSED)
		})
	}
	if repeat {
		testNoError(t, syscall.Kill(pid, sig))
	}
	if mode == "slow-ready" {
		writeServeFile(t, pidFile+".ready", "", 0o600)
	}
	wait()
	if mode == "" {
		waitServeCondition(t, ctx, "driver exit", func() bool { return proc.Probe(driver) == proc.Gone })
	} else {
		if proc.Probe(driver) != proc.Gone {
			t.Errorf("driver %d survived gateway exit", driver)
		}
		if res := <-result; res.err == nil && res.status == http.StatusOK {
			t.Error("driver became usable after shutdown started")
		}
	}
	requireBridgeScratchGone(t, tmp)
	requireServeFilesGone(t, filepath.Join(state, "auth", ".sigprov.bridge"), daemonclient.DaemonRecordPath(state), daemonclient.DaemonSocketPath(state))
}

func driverStack(pidFile, bridgeLog string) string {
	raw, err := os.ReadFile(pidFile)
	if err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
			stamp, _ := proc.StartToken(pid)
			proc.SignalIfSame(pid, stamp, syscall.SIGUSR1)
			time.Sleep(200 * time.Millisecond)
		}
	}
	diag, _ := os.ReadFile(bridgeLog)
	return string(diag)
}

func TestSignalDriverBindsWithoutReverseDNS(t *testing.T) {
	state := t.TempDir()
	driver := filepath.Join(state, "driver")
	writeServeFile(t, driver, signalDriver, 0o755)
	shim := filepath.Join(state, "dns-shim")
	testNoError(t, os.MkdirAll(shim, 0o700))
	writeServeFile(t, filepath.Join(shim, "sitecustomize.py"),
		"import socket\n\ndef _refuse(name=''):\n    raise RuntimeError('reverse DNS lookup attempted: ' + name)\n\nsocket.getfqdn = _refuse\n", 0o600)
	pidFile := filepath.Join(state, "bridge.pid")
	ctx, cancel := context.WithTimeout(t.Context(), bridge.StopWaitBudget)
	defer cancel()
	cmd := exec.CommandContext(ctx, driver, "0", pidFile, "", state)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+shim)
	var stderr lockedBuf
	cmd.Stderr = &stderr
	testNoError(t, cmd.Start())
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	portFile := pidFile + ".port"
	waitServeCondition(t, ctx, "driver port file", func() bool {
		select {
		case <-done:
			t.Fatalf("signal driver exited before binding (err=%v): %s", waitErr, stderr.String())
		default:
		}
		_, err := os.Stat(portFile)
		return err == nil
	})
	rawPort, err := os.ReadFile(portFile)
	testNoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strings.TrimSpace(string(rawPort))+"/v1/models", nil)
	testNoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("driver request: %v; stderr: %s", err, stderr.String())
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("driver request = %d; stderr: %s", resp.StatusCode, stderr.String())
	}
}

func TestDaemonMainSIGQUITCleansUpRuntimeState(t *testing.T) {
	state, profiles := testGatewayDirs(t)
	pid, wait, _ := startSignalChild(t, ServerConfig{StateDir: state, ProfileDirs: profiles}, "daemon", nil)
	ctx, cancel := context.WithTimeout(t.Context(), daemonShutdownTimeout)
	defer cancel()
	socket := daemonclient.DaemonSocketPath(state)
	waitServeCondition(t, ctx, "daemon control socket", func() bool {
		_, err := daemonclient.ProbeDaemonHealth(socket)
		return err == nil
	})
	testNoError(t, syscall.Kill(pid, syscall.SIGQUIT))
	wait()
	requireServeFilesGone(t, daemonclient.DaemonRecordPath(state), socket)
}

func TestAcquireBridgeCancellationKillsTERMResistantDriver(t *testing.T) {
	state := t.TempDir()
	core, tmp, pidFile := signalDriverFixture(t, state, "never-ready")
	ctx, cancel := context.WithTimeout(t.Context(), bridge.StopWaitBudget)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := AcquireBridge(ctx, state, core, testCoreVersion, filepath.Join(state, "bridge.log"), "sigprov", io.Discard)
		done <- err
	}()
	pid := waitSignalDriver(t, ctx, pidFile)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireBridge = %v, want context.Canceled", err)
	}
	if proc.Probe(pid) != proc.Gone {
		t.Errorf("TERM-resistant driver %d survived cancellation", pid)
	}
	requireBridgeScratchGone(t, tmp)
}
