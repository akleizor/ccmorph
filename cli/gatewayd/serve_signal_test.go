package gatewayd

import (
	"bufio"
	"bytes"
	"errors"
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

func TestServeSignalHelperSubprocess(t *testing.T) {
	switch os.Getenv("CCMORPH_SERVE_SIG_HELPER") {
	case "serve":
		state := os.Getenv("CCMORPH_TEST_STATE")
		profiles := os.Getenv("CCMORPH_TEST_PROFILES")
		core := os.Getenv("CCMORPH_TEST_CORE")
		os.Exit(ServeIO(state, profiles, core, "0.6.76", []string{"--listen", "127.0.0.1:0", "--no-auth"}, os.Stdout, os.Stderr, nil))
	case "daemon":
		state := os.Getenv("CCMORPH_TEST_STATE")
		profiles := os.Getenv("CCMORPH_TEST_PROFILES")
		os.Exit(RunDaemon([]string{"--state-dir", state, "--profile-dirs", profiles}, "0.6.76"))
	case "bridge-start":
		for i, a := range os.Args {
			if a == "--" && i+3 < len(os.Args) && os.Args[i+1] == "util" && os.Args[i+2] == "bridge-start" {
				os.Exit(bridge.NewBridgeStartVerb(bridge.GatewayHooks{})(os.Args[i+3:], os.Stdin, os.Stdout, os.Stderr))
			}
		}
		os.Exit(2)
	}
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
				runServeSignalCase(t, sig, tgt.send)
			})
		}
	}
}

func runServeSignalCase(t *testing.T, sig syscall.Signal, send func(int, syscall.Signal) error) {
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
	driverScript := `#!/usr/bin/env python3
import http.server, os, sys
port, pidfile = int(sys.argv[1]), sys.argv[2]
with open(pidfile, "w") as f:
    f.write(f"{os.getpid()}\n")
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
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
		strconv.Quote(pidFile) + `,"{{tmp}}"]}`
	if err := os.WriteFile(filepath.Join(state, "drivers", "sigprov.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "sigprov.conf"), []byte("type=provider\nprovider=sigprov\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	core := filepath.Join(state, "ccmorph-core")
	coreScript := "#!/bin/sh\nexec env CCMORPH_SERVE_SIG_HELPER=bridge-start " +
		paths.ShellQuote(os.Args[0]) + " -test.run=^TestServeSignalHelperSubprocess$ -- \"$@\"\n"
	if err := os.WriteFile(core, []byte(coreScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestServeSignalHelperSubprocess$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"CCMORPH_SERVE_SIG_HELPER=serve",
		"CCMORPH_TEST_STATE="+state,
		"CCMORPH_TEST_PROFILES="+profiles,
		"CCMORPH_TEST_CORE="+core,
		"HOME="+state,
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

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get("http://" + addr + "/p/sigprov/v1/models")
	if err != nil {
		t.Fatalf("GET /p/sigprov/v1/models: %v (stderr=%s)", err, stderr.String())
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /p/sigprov/v1/models status = %d, want 200", resp.StatusCode)
	}

	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("bridge pid file missing: %v", err)
	}
	bridgePID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || bridgePID <= 0 {
		t.Fatalf("invalid bridge pid %q", rawPID)
	}
	t.Cleanup(func() { _ = syscall.Kill(bridgePID, syscall.SIGKILL) })

	if err := send(cmd.Process.Pid, sig); err != nil {
		t.Fatalf("send %v to serve: %v", sig, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve exited with error on %v: %v (stderr=%s)", sig, err, stderr.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("serve did not exit on %v: %s", sig, stderr.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(bridgePID, 0), syscall.ESRCH) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !errors.Is(syscall.Kill(bridgePID, 0), syscall.ESRCH) {
		t.Fatalf("provider bridge pid %d survived serve %v", bridgePID, sig)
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

	cmd := exec.Command(os.Args[0], "-test.run=^TestServeSignalHelperSubprocess$")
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
