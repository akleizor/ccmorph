package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSignalsIgnoresSIGINTWhenChildRunning(t *testing.T) {
	l := newLaunchController(&runtimeEnv{})
	l.session.mu.Lock()
	l.session.run.child = &os.Process{Pid: 1}
	l.session.mu.Unlock()

	sigs := make(chan os.Signal, 2)
	stop := make(chan struct{})
	sigExit := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.session.signals(sigs, stop, nil, sigExit)
	}()

	sigs <- syscall.SIGINT
	sigs <- syscall.SIGQUIT
	time.Sleep(40 * time.Millisecond)
	if err := l.session.routes.prepCtx().Err(); err != nil {
		t.Fatalf("prepCtx cancelled while child was running: %v", err)
	}
	select {
	case rc := <-sigExit:
		t.Fatalf("unexpected sigExit=%d while child was running", rc)
	default:
	}

	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("signals goroutine did not exit after stop closed")
	}
}

func TestLaunchMainSIGINTSubprocess(t *testing.T) {
	if os.Getenv("CCMORPH_SIGINT_HELPER") != "1" {
		return
	}
	if os.Getenv("CCMORPH_BRIDGE_START_HELPER") == "1" {
		// Invoked as fake ccmorph-core: args after "--" are `util bridge-start ...`.
		for i, a := range os.Args {
			if a == "--" && i+3 < len(os.Args) && os.Args[i+1] == "util" && os.Args[i+2] == "bridge-start" {
				os.Exit(bridge.NewBridgeStartVerb(bridge.GatewayHooks{})(os.Args[i+3:], os.Stdin, os.Stdout, os.Stderr))
			}
		}
		os.Exit(2)
	}
	if os.Getenv("CCMORPH_USE_HELPER") == "1" {
		os.Exit(Verb([]string{"main", "use", os.Getenv("CCMORPH_TEST_PROFILE")}))
	}
	if os.Getenv("CCMORPH_ROUTE_ENV_HELPER") == "1" {
		os.Exit(Verb([]string{"main", "_route_env", os.Getenv("CCMORPH_TEST_PROFILE")}))
	}
	if os.Getenv("CCMORPH_ENV_HELPER") == "1" {
		os.Exit(Verb([]string{"main", "_env", os.Getenv("CCMORPH_TEST_PROFILE")}))
	}
	profile := os.Getenv("CCMORPH_TEST_PROFILE")
	if profile == "" {
		profile = "siggw"
	}
	os.Exit(Main([]string{"-a", profile, "--model", "m1", "-p", "hi"}))
}

var allLaunchSignals = []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}

type signalTarget struct {
	name string
	send func(pid int, sig syscall.Signal) error
}

var launchSignalTargets = []signalTarget{
	{name: "pid", send: func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }},
	{name: "pgrp", send: func(pid int, sig syscall.Signal) error { return syscall.Kill(-pid, sig) }},
}

func assertSignaled(t *testing.T, err error, want syscall.Signal, stderr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("subprocess exited 0 after %v; stderr=%s", want, stderr)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("unexpected wait error: %v", err)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		t.Fatalf("unexpected WaitStatus type: %T", exitErr.Sys())
	}
	if !(ws.Signaled() && ws.Signal() == want) && ws.ExitStatus() != 128+int(want) {
		t.Fatalf("unexpected termination after %v: signaled=%v sig=%v exit=%d stderr=%s",
			want, ws.Signaled(), ws.Signal(), ws.ExitStatus(), stderr)
	}
}

func waitForPIDFile(t *testing.T, path string, done <-chan error, stderr *lockedBuffer) int {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		select {
		case err := <-done:
			t.Fatalf("subprocess exited before writing %s (err=%v): %s", path, err, stderr.String())
		default:
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; stderr=%s", path, stderr.String())
	return 0
}

func assertProcessGone(t *testing.T, pid int, label string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("%s pid %d still alive after launcher exited on signal", label, pid)
}

func TestLaunchMainSIGINTCancelsBlockedDaemonLease(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ccm-sig-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	for _, tc := range []struct {
		name, state string
		fallback    bool
	}{
		{"short", root, false},
		{"long", filepath.Join(root, strings.Repeat("state", 20)), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSIGINTCancelsBlockedDaemonLease(t, tc.state, tc.fallback)
		})
	}
}

func testSIGINTCancelsBlockedDaemonLease(t *testing.T, state string, fallback bool) {
	t.Helper()
	// Gateway server that answers /v1/models immediately so launch reaches adapterStart.
	gw := http.NewServeMux()
	gw.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
	})
	gwLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gwSrv := &http.Server{Handler: gw}
	go func() { _ = gwSrv.Serve(gwLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if gwSrv.Shutdown(ctx) != nil {
			_ = gwSrv.Close()
		}
		_ = gwLn.Close()
	})

	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "siggw"), 0o700); err != nil {
		t.Fatal(err)
	}
	conf := "type=apikey\nbase_url=http://" + gwLn.Addr().String() + "\napi_key=sk-test\n"
	if err := os.WriteFile(filepath.Join(state, "siggw.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pre-approve the key so launch skips interactive prompts and proceeds to adapterStart.
	if err := os.WriteFile(filepath.Join(profiles, "siggw", ".claude.json"),
		[]byte(`{"customApiKeyResponses":{"approved":["sk-test"],"rejected":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake daemon that answers /health and blocks on /lease headers until closed.
	sockPath := daemonclient.DaemonSocketPath(state)
	real, err := filepath.EvalSymlinks(state)
	if err != nil {
		t.Fatal(err)
	}
	direct := filepath.Join(real, "run", "daemon.sock")
	if (len(direct) > 95) != fallback || (sockPath != direct) != fallback {
		t.Fatalf("socket %q for direct path %q: want fallback=%v", sockPath, direct, fallback)
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	inLease := make(chan struct{}, 1)
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(daemonclient.DaemonHealth{PID: os.Getpid(), Version: Version})
	})
	mux.HandleFunc("/lease", func(w http.ResponseWriter, r *http.Request) {
		select {
		case inLease <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	srv := &http.Server{Handler: mux}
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

	libexec := t.TempDir()
	core := filepath.Join(libexec, "ccmorph-core")
	if err := os.WriteFile(core, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchMainSIGINTSubprocess$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_SIGINT_HELPER=1",
		"_CCMORPH_DIR="+state,
		"_CCMORPH_PROFILE_DIRS="+profiles,
		"_CCMORPH_LIBEXEC_DIR="+libexec,
		"_CCMORPH_LOG="+os.DevNull,
		"HOME="+state,
	)
	// Keep the child in this fixture's HOME and TMPDIR so both sides choose
	// the same fallback socket path.
	vouchHome(t, cmd, state)
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case <-inLease:
	case err := <-done:
		t.Fatalf("subprocess exited before reaching /lease (err=%v): %s", err, stderr.String())
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("subprocess did not reach /lease in time: %s", stderr.String())
	}

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}

	select {
	case err := <-done:
		assertSignaled(t, err, syscall.SIGINT, stderr.String())
		if strings.Contains(stderr.String(), "Check the route:") {
			t.Fatalf("cancelled launch printed misleading route hint:\n%s", stderr.String())
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("launch ignored SIGINT while blocked on /lease; stderr=%s", stderr.String())
	}
}

func runProviderBridgeSignalCase(t *testing.T, extraEnv []string, sig syscall.Signal, tgt signalTarget) {
	t.Helper()
	state := t.TempDir()
	tmpRoot := filepath.Join(state, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}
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
	driverScript := "#!/bin/sh\necho $$ > " + paths.ShellSingleQuote(pidFile) + "\nexec sleep 30\n"
	if err := os.WriteFile(driverBin, []byte(driverScript), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"schema_version":1,"provider":"sigprov","name":"SigProv","binary":` + strconv.Quote(driverBin) + `,"uses_auth_dir":true,"start_args":["--tmp={{tmp}}"]}`
	if err := os.WriteFile(filepath.Join(state, "drivers", "sigprov.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "sigprov.conf"), []byte("type=provider\nprovider=sigprov\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	libexec := filepath.Join(state, "libexec")
	if err := os.MkdirAll(libexec, 0o700); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(libexec, "ccmorph-core")
	coreWrapper := "#!/bin/sh\nexec env CCMORPH_SIGINT_HELPER=1 CCMORPH_BRIDGE_START_HELPER=1 " +
		paths.ShellSingleQuote(os.Args[0]) + " -test.run=^TestLaunchMainSIGINTSubprocess$ -- \"$@\"\n"
	if err := os.WriteFile(core, []byte(coreWrapper), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchMainSIGINTSubprocess$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"CCMORPH_SIGINT_HELPER=1",
		"CCMORPH_TEST_PROFILE=sigprov",
		"_CCMORPH_DIR="+state,
		"_CCMORPH_PROFILE_DIRS="+profiles,
		"_CCMORPH_LIBEXEC_DIR="+libexec,
		"_CCMORPH_LOG="+os.DevNull,
		"HOME="+state,
		"TMPDIR="+tmpRoot,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	bridgePID := waitForPIDFile(t, pidFile, done, &stderr)
	t.Cleanup(func() { _ = syscall.Kill(bridgePID, syscall.SIGKILL) })

	if err := tgt.send(cmd.Process.Pid, sig); err != nil {
		t.Fatalf("send %v (%s): %v", sig, tgt.name, err)
	}
	select {
	case err := <-done:
		assertSignaled(t, err, sig, stderr.String())
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("process did not exit on %v (%s) during bridge-start; stderr=%s", sig, tgt.name, stderr.String())
	}

	assertProcessGone(t, bridgePID, "detached provider bridge")
	if _, err := os.Stat(filepath.Join(state, "auth", ".sigprov.bridge")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected .sigprov.bridge record left on disk: err=%v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(tmpRoot, "ccmorph-bridge-*")); len(left) != 0 {
		t.Fatalf("unexpected bridge scratch dirs left behind: %v", left)
	}
}

func TestLaunchMainSignalStopsUnrecordedProviderBridge(t *testing.T) {
	for _, tgt := range launchSignalTargets {
		for _, sig := range allLaunchSignals {
			t.Run(tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runProviderBridgeSignalCase(t, nil, sig, tgt)
			})
		}
	}
}

func TestRouteEnvSignalStopsUnrecordedProviderBridge(t *testing.T) {
	for _, tgt := range launchSignalTargets {
		for _, sig := range allLaunchSignals {
			t.Run(tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runProviderBridgeSignalCase(t, []string{"CCMORPH_ROUTE_ENV_HELPER=1"}, sig, tgt)
			})
		}
	}
}

func runPrepareSignalCase(t *testing.T, extraEnv []string, profileName, checkAbsence string, sig syscall.Signal, tgt signalTarget) {
	t.Helper()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, profileName), 0o700); err != nil {
		t.Fatal(err)
	}
	shellPIDFile := filepath.Join(state, "prep-shell.pid")
	childPIDFile := filepath.Join(state, "prep-child.pid")
	hookCmd := "sleep 30 & echo $! > " + paths.ShellSingleQuote(childPIDFile) + "; echo $$ > " + paths.ShellSingleQuote(shellPIDFile) + "; wait"
	conf := "type=apikey\nbase_url=http://127.0.0.1:9\napi_key=sk-test\nprepare_cmd=" + hookCmd + "\n"
	if err := os.WriteFile(filepath.Join(state, profileName+".conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	libexec := t.TempDir()
	claudePIDFile := filepath.Join(state, "claude.pid")
	fakeCore := "#!/bin/sh\necho $$ > " + paths.ShellSingleQuote(claudePIDFile) + "\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte(fakeCore), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchMainSIGINTSubprocess$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"CCMORPH_SIGINT_HELPER=1",
		"CCMORPH_TEST_PROFILE="+profileName,
		"_CCMORPH_DIR="+state,
		"_CCMORPH_PROFILE_DIRS="+profiles,
		"_CCMORPH_LIBEXEC_DIR="+libexec,
		"_CCMORPH_LOG="+os.DevNull,
		"HOME="+state,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	shellPID := waitForPIDFile(t, shellPIDFile, done, &stderr)
	childPID := waitForPIDFile(t, childPIDFile, done, &stderr)
	t.Cleanup(func() {
		_ = syscall.Kill(shellPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	if err := tgt.send(cmd.Process.Pid, sig); err != nil {
		t.Fatalf("send %v (%s): %v", sig, tgt.name, err)
	}
	select {
	case err := <-done:
		assertSignaled(t, err, sig, stderr.String())
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("process did not exit on %v (%s) during prepare_cmd; stderr=%s", sig, tgt.name, stderr.String())
	}

	assertProcessGone(t, shellPID, "prepare_cmd shell")
	assertProcessGone(t, childPID, "prepare_cmd child")
	if checkAbsence == "claude" {
		if b, err := os.ReadFile(claudePIDFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			t.Fatalf("claude started after %v cancelled prepare_cmd (pid=%s)", sig, strings.TrimSpace(string(b)))
		}
	} else if checkAbsence == "active" {
		if _, err := os.Stat(filepath.Join(state, "active")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cancelled ccmorph use wrote active file: err=%v", err)
		}
	}
}

func runPrelaunchSignalCase(t *testing.T, extraEnv []string, checkClaude bool, sig syscall.Signal, tgt signalTarget) {
	t.Helper()
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(filepath.Join(profiles, "sigpre"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "sigpre.conf"), []byte("type=token\ntoken=tok-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hookPIDFile := filepath.Join(state, "prelaunch.pid")
	childPIDFile := filepath.Join(state, "prelaunch-child.pid")
	hookBin := filepath.Join(state, "prelaunch-hook")
	hookScript := "#!/bin/sh\nsleep 30 &\necho $! > " + paths.ShellSingleQuote(childPIDFile) +
		"\necho $$ > " + paths.ShellSingleQuote(hookPIDFile) + "\nwait\n"
	if err := os.WriteFile(hookBin, []byte(hookScript), 0o755); err != nil {
		t.Fatal(err)
	}
	libexec := t.TempDir()
	claudePIDFile := filepath.Join(state, "claude.pid")
	fakeCore := "#!/bin/sh\necho $$ > " + paths.ShellSingleQuote(claudePIDFile) + "\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(libexec, "ccmorph-core"), []byte(fakeCore), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestLaunchMainSIGINTSubprocess$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"CCMORPH_SIGINT_HELPER=1",
		"CCMORPH_TEST_PROFILE=sigpre",
		"CCMORPH_PRELAUNCH="+hookBin,
		"_CCMORPH_DIR="+state,
		"_CCMORPH_PROFILE_DIRS="+profiles,
		"_CCMORPH_LIBEXEC_DIR="+libexec,
		"_CCMORPH_LOG="+os.DevNull,
		"HOME="+state,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	hookPID := waitForPIDFile(t, hookPIDFile, done, &stderr)
	childPID := waitForPIDFile(t, childPIDFile, done, &stderr)
	t.Cleanup(func() {
		_ = syscall.Kill(hookPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	if err := tgt.send(cmd.Process.Pid, sig); err != nil {
		t.Fatalf("send %v (%s): %v", sig, tgt.name, err)
	}
	select {
	case err := <-done:
		assertSignaled(t, err, sig, stderr.String())
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("process did not exit on %v (%s) during prelaunch; stderr=%s", sig, tgt.name, stderr.String())
	}

	assertProcessGone(t, hookPID, "prelaunch hook")
	assertProcessGone(t, childPID, "prelaunch child")
	if checkClaude {
		if b, err := os.ReadFile(claudePIDFile); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			t.Fatalf("claude started after %v cancelled prelaunch (pid=%s)", sig, strings.TrimSpace(string(b)))
		}
	}
}

func TestLaunchMainSignalStopsPrelaunchAndPrepareHooks(t *testing.T) {
	for _, tgt := range launchSignalTargets {
		for _, sig := range allLaunchSignals {
			t.Run("prepare_cmd/"+tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runPrepareSignalCase(t, nil, "sigprep", "claude", sig, tgt)
			})
			t.Run("prelaunch/"+tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runPrelaunchSignalCase(t, nil, true, sig, tgt)
			})
		}
	}
}

func TestEnvSignalStopsPrelaunchHook(t *testing.T) {
	for _, tgt := range launchSignalTargets {
		for _, sig := range allLaunchSignals {
			t.Run(tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runPrelaunchSignalCase(t, []string{"CCMORPH_ENV_HELPER=1"}, false, sig, tgt)
			})
		}
	}
}

func TestUseProfileSignalStopsPrepareHook(t *testing.T) {
	for _, tgt := range launchSignalTargets {
		for _, sig := range allLaunchSignals {
			t.Run(tgt.name+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				runPrepareSignalCase(t, []string{"CCMORPH_USE_HELPER=1"}, "useprep", "active", sig, tgt)
			})
		}
	}
}
