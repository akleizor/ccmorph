package gatewayd

import (
	"bufio"
	"bytes"
	"context"
	"errors"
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

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runServeSignalTestHelper(mode string) int {
	switch mode {
	case "serve":
		state := os.Getenv("CCMORPH_TEST_STATE")
		profiles := os.Getenv("CCMORPH_TEST_PROFILES")
		core := os.Getenv("CCMORPH_TEST_CORE")
		return ServeIO(state, profiles, core, "0.6.76", []string{"--listen", "127.0.0.1:0", "--no-auth"}, os.Stdout, os.Stderr, nil)
	case "daemon":
		state := os.Getenv("CCMORPH_TEST_STATE")
		profiles := os.Getenv("CCMORPH_TEST_PROFILES")
		return RunDaemon([]string{"--state-dir", state, "--profile-dirs", profiles}, "0.6.76")
	case "bridge-start":
		for i, a := range os.Args {
			if a == "--" && i+3 < len(os.Args) && os.Args[i+1] == "util" && os.Args[i+2] == "bridge-start" {
				return bridge.NewBridgeStartVerb(bridge.GatewayHooks{})(os.Args[i+3:], os.Stdin, os.Stdout, os.Stderr)
			}
		}
	}
	return 2
}

func TestServeSignalCleansUpProviderBridgeAndDaemonState(t *testing.T) {
	signals := []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}
	targets := []struct {
		name string
		send func(int, syscall.Signal) error
	}{
		{name: "pid", send: func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }},
		{name: "pgrp", send: func(pid int, sig syscall.Signal) error { return syscall.Kill(-pid, sig) }},
	}
	for _, tgt := range targets {
		for _, sig := range signals {
			t.Run(tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runServeSignalCase(t, sig, tgt.send, "", false)
			})
		}
	}
}

func TestServeSIGTERMJoinsBridgeStartAudit20(t *testing.T) {
	for _, mode := range []string{"never-ready", "slow-ready"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			runServeSignalCase(t, syscall.SIGTERM, syscall.Kill, mode, false)
		})
	}
}

func TestServeSecondSIGTERMKeepsCleaningUpAudit21(t *testing.T) {
	t.Parallel()
	runServeSignalCase(t, syscall.SIGTERM, syscall.Kill, "never-ready", true)
}

func runServeSignalCase(t *testing.T, sig syscall.Signal, send func(int, syscall.Signal) error, startupMode string, repeat bool) {
	t.Helper()
	state, err := os.MkdirTemp("", "servesig")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })

	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "sigprov"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "auth", "sigprov"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "drivers"), 0o700); err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(state, "bridge.pid")
	driverBin := filepath.Join(state, "fake-driver")
	tmpRoot := filepath.Join(state, "tmp")
	if err := os.Mkdir(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	driverScript := `#!/usr/bin/env python3
import http.server, os, signal, sys, time
port, pidfile = int(sys.argv[1]), sys.argv[2]
mode = sys.argv[4]
if mode:
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
with open(pidfile + ".new", "w") as f:
    f.write(f"{os.getpid()}\n")
os.replace(pidfile + ".new", pidfile)
if mode == "never-ready":
    signal.pause()
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if mode == "slow-ready":
            open(pidfile + ".probe", "a").close()
            while not os.path.exists(pidfile + ".ready"):
                time.sleep(0.01)
        body = b'{"data":[{"id":"demo-model"}]}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args): pass
http.server.HTTPServer(("127.0.0.1", port), H).serve_forever()
`
	if err := os.WriteFile(driverBin, []byte(driverScript), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"schema_version":1,"provider":"sigprov","name":"SigProv","binary":` +
		strconv.Quote(driverBin) +
		`,"uses_auth_dir":true,"start_args":["{{port}}",` +
		strconv.Quote(pidFile) + `,"{{tmp}}",` + strconv.Quote(startupMode) + `]}`
	if err := os.WriteFile(filepath.Join(state, "drivers", "sigprov.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "sigprov.conf"), []byte("type=provider\nprovider=sigprov\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	core := filepath.Join(state, "ccmorph-core")
	coreScript := "#!/bin/sh\nexec env CCMORPH_SERVE_SIG_HELPER=bridge-start " +
		paths.ShellQuote(os.Args[0]) + " -- \"$@\"\n"
	if err := os.WriteFile(core, []byte(coreScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0])
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"CCMORPH_SERVE_SIG_HELPER=serve",
		"CCMORPH_TEST_STATE="+state,
		"CCMORPH_TEST_PROFILES="+profiles,
		"CCMORPH_TEST_CORE="+core,
		"HOME="+state,
		"TMPDIR="+tmpRoot,
		"GORACE=atexit_sleep_ms=0",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr lockedBuf
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})

	readyLine := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "READY ") {
				readyLine <- line
				return
			}
		}
	}()

	var addr string
	select {
	case line := <-readyLine:
		for _, f := range strings.Fields(line) {
			if v, ok := strings.CutPrefix(f, "addr="); ok {
				addr = v
			}
		}
	case err := <-done:
		t.Fatalf("serve exited before READY (err=%v): %s", err, stderr.String())
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("timed out waiting for serve READY: %s", stderr.String())
	}
	if addr == "" {
		t.Fatalf("READY line missing addr")
	}

	ctx, cancel := context.WithTimeout(t.Context(), bridge.StopWaitBudget+daemonShutdownTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/p/sigprov/v1/models", nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var status int
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			status = resp.StatusCode
		}
	}()
	defer func() { cancel(); <-requestDone }()
	if startupMode == "" {
		<-requestDone
		if status != http.StatusOK {
			t.Fatalf("GET /p/sigprov/v1/models status = %d, want 200 (stderr=%s)", status, stderr.String())
		}
	}
	var bridgePID int
	waitServeSignalCondition(t, ctx, func() bool {
		rawPID, _ := os.ReadFile(pidFile)
		bridgePID, _ = strconv.Atoi(strings.TrimSpace(string(rawPID)))
		return bridgePID > 0
	}, "driver PID", &stderr)
	t.Cleanup(func() {
		if proc.Probe(bridgePID) != proc.Gone {
			_ = syscall.Kill(bridgePID, syscall.SIGKILL)
		}
	})
	if startupMode == "slow-ready" {
		waitServeSignalCondition(t, ctx, func() bool {
			_, err := os.Stat(pidFile + ".probe")
			return err == nil
		}, "driver readiness probe", &stderr)
	}

	if err := send(cmd.Process.Pid, sig); err != nil {
		t.Fatalf("send %v to serve: %v", sig, err)
	}
	if startupMode == "slow-ready" || repeat {
		waitServeSignalCondition(t, ctx, func() bool {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return errors.Is(err, syscall.ECONNREFUSED)
			}
			_ = conn.Close()
			return false
		}, "gateway to stop listening", &stderr)
	}
	if repeat {
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case err := <-done:
			t.Fatalf("serve exited before the second SIGTERM: %v (stderr=%s)", err, stderr.String())
		case <-timer.C:
		}
		if err := send(cmd.Process.Pid, sig); err != nil {
			t.Fatalf("send second %v to serve: %v", sig, err)
		}
	}
	if startupMode == "slow-ready" {
		if err := os.WriteFile(pidFile+".ready", nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve exited with error on %v: %v (stderr=%s)", sig, err, stderr.String())
		}
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("serve did not exit on %v: %s", sig, stderr.String())
	}

	if startupMode == "" {
		waitServeSignalCondition(t, ctx, func() bool { return proc.Probe(bridgePID) == proc.Gone }, "driver exit", &stderr)
	} else if proc.Probe(bridgePID) != proc.Gone {
		t.Errorf("provider bridge pid %d survived serve %v", bridgePID, sig)
	}
	<-requestDone
	if startupMode != "" && status == http.StatusOK {
		t.Error("bridge became usable after shutdown began")
	}
	if scratch, err := filepath.Glob(filepath.Join(tmpRoot, "ccmorph-bridge-*")); err != nil || len(scratch) != 0 {
		t.Errorf("bridge scratch after shutdown = %v, %v; want none", scratch, err)
	}
	for _, p := range []string{
		filepath.Join(state, "auth", ".sigprov.bridge"),
		daemonclient.DaemonRecordPath(state),
		daemonclient.DaemonSocketPath(state),
	} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale runtime file %s left after serve %v: err=%v", p, sig, err)
		}
	}
}

func waitServeSignalCondition(t *testing.T, ctx context.Context, ready func() bool, what string, stderr *lockedBuf) {
	t.Helper()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v (stderr=%s)", what, ctx.Err(), stderr.String())
		case <-tick.C:
		}
	}
}

func TestDaemonMainSIGQUITCleansUpRuntimeState(t *testing.T) {
	state, err := os.MkdirTemp("", "daemonsig")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		"CCMORPH_SERVE_SIG_HELPER=daemon",
		"CCMORPH_TEST_STATE="+state,
		"CCMORPH_TEST_PROFILES="+profiles,
		"HOME="+state,
	)
	var stderr lockedBuf
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	recPath := daemonclient.DaemonRecordPath(state)
	sockPath := daemonclient.DaemonSocketPath(state)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(recPath); err == nil {
			if _, serr := os.Stat(sockPath); serr == nil {
				break
			}
		}
		select {
		case err := <-done:
			t.Fatalf("daemon exited before ready: %v (stderr=%s)", err, stderr.String())
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("daemon exited non-zero on SIGQUIT: %v (stderr=%s)", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("daemon did not exit on SIGQUIT (stderr=%s)", stderr.String())
	}
	for _, p := range []string{recPath, sockPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale daemon file %s left after SIGQUIT: err=%v", p, err)
		}
	}
}

func TestAcquireBridgeCancellationKillsTERMResistantDriver(t *testing.T) {
	state := t.TempDir()
	tmpRoot := filepath.Join(state, "tmp")
	for _, dir := range []string{tmpRoot, filepath.Join(state, "drivers")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	pidFile := filepath.Join(state, "driver.pid")
	driver := filepath.Join(state, "driver")
	core := filepath.Join(state, "ccmorph-core")
	for path, body := range map[string]string{
		driver: `#!/bin/sh
trap '' TERM
printf '%s\n' "$$" > "$1"
exec sleep 60
`,
		core: "#!/bin/sh\nexec env CCMORPH_SERVE_SIG_HELPER=bridge-start TMPDIR=" + paths.ShellQuote(tmpRoot) + " " + paths.ShellQuote(os.Args[0]) + " -- \"$@\"\n",
		filepath.Join(state, "drivers", "sigprov.json"): `{"schema_version":1,"provider":"sigprov","name":"SigProv","binary":` +
			strconv.Quote(driver) + `,"start_args":[` + strconv.Quote(pidFile) + `,"{{tmp}}"]}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeGatewayConf(t, state, "sigprov", "type=provider\nprovider=sigprov\n")
	ctx, cancel := context.WithTimeout(t.Context(), bridge.StopWaitBudget)
	defer cancel()
	done := make(chan error, 1)
	var stderr lockedBuf
	go func() {
		_, err := AcquireBridge(ctx, state, core, testCoreVersion, filepath.Join(state, "bridge.log"), "sigprov", &stderr)
		done <- err
	}()
	var pid int
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for pid == 0 {
		select {
		case err := <-done:
			t.Fatalf("AcquireBridge exited before the driver started: %v (%s)", err, stderr.String())
		case <-ctx.Done():
			t.Fatalf("driver never reported its PID: %s", stderr.String())
		case <-tick.C:
			raw, _ := os.ReadFile(pidFile)
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireBridge = %v, want context.Canceled", err)
	}
	if proc.Probe(pid) != proc.Gone {
		t.Errorf("TERM-resistant driver %d survived AcquireBridge cancellation", pid)
	}
	scratch, err := filepath.Glob(filepath.Join(tmpRoot, "ccmorph-bridge-*"))
	if err != nil || len(scratch) != 0 {
		t.Errorf("bridge scratch after cancellation = %v, %v; want none", scratch, err)
	}
}
