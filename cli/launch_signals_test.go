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
func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

var allLaunchSignals = []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}

func TestSignalsIgnoresSIGINTWhenChildRunning(t *testing.T) {
	l := newLaunchController(&runtimeEnv{})
	l.session.mu.Lock()
	l.session.run.child = &os.Process{Pid: 1}
	l.session.mu.Unlock()
	sigs, stop, sigExit, done := make(chan os.Signal), make(chan struct{}), make(chan int, 1), make(chan struct{})
	go func() { defer close(done); l.session.signals(sigs, stop, nil, sigExit) }()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGQUIT, syscall.SIGINT} {
		sigs <- sig
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("signals goroutine did not exit after stop closed")
	}
	if err := l.session.routes.prepCtx().Err(); err != nil {
		t.Fatalf("prepCtx cancelled while child running: %v", err)
	}
	select {
	case rc := <-sigExit:
		t.Fatalf("unexpected sigExit=%d while child running", rc)
	default:
	}
}

func TestLaunchMainSIGINTSubprocess(t *testing.T) {
	if os.Getenv("CCMORPH_SIGINT_HELPER") != "1" {
		return
	}
	if os.Getenv("CCMORPH_BRIDGE_START_HELPER") == "1" {
		for i, a := range os.Args {
			if a == "--" && i+4 < len(os.Args) && os.Args[i+1] == "--internal" && os.Args[i+2] == "util" && os.Args[i+3] == "bridge-start" {
				os.Exit(bridge.NewBridgeStartVerb(bridge.GatewayHooks{})(os.Args[i+4:], os.Stdin, os.Stdout, os.Stderr))
			}
		}
		os.Exit(2)
	}
	p := os.Getenv("CCMORPH_TEST_PROFILE")
	if p == "" {
		p = "siggw"
	}
	for _, m := range [][2]string{{"CCMORPH_USE_HELPER", "use"}, {"CCMORPH_ROUTE_ENV_HELPER", "_route_env"}, {"CCMORPH_ENV_HELPER", "_env"}} {
		if os.Getenv(m[0]) == "1" {
			os.Exit(Verb([]string{"main", m[1], p}))
		}
	}
	os.Exit(Main([]string{"-a", p, "--model", "m1", "-p", "hi"}))
}

func assertSignaled(t *testing.T, err error, want syscall.Signal, stderr string) {
	t.Helper()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected ExitError after %v, got %v; stderr=%s", want, err, stderr)
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); !ok || (!(ws.Signaled() && ws.Signal() == want) && ws.ExitStatus() != 128+int(want)) {
		t.Fatalf("unexpected termination after %v: waitStatus=%v ok=%v stderr=%s", want, ws, ok, stderr)
	}
}

func waitForPIDFile(t *testing.T, path string, done <-chan error, stderr *lockedBuffer) int {
	t.Helper()
	for d := time.Now().Add(15 * time.Second); time.Now().Before(d); time.Sleep(15 * time.Millisecond) {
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
	}
	t.Fatalf("timed out waiting for %s; stderr=%s", path, stderr.String())
	return 0
}

func assertProcessGone(t *testing.T, pid int, label string) {
	t.Helper()
	for d := time.Now().Add(2 * time.Second); time.Now().Before(d); time.Sleep(20 * time.Millisecond) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("%s pid %d still alive after launcher exited on signal", label, pid)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mustMkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		must(t, os.MkdirAll(d, 0o700))
	}
}
func mustWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	mustMkdirs(t, filepath.Dir(path))
	must(t, os.WriteFile(path, []byte(content), mode))
}
func signalEnv(state, profiles, libexec string, extra ...string) []string {
	return append([]string{"CCMORPH_SIGINT_HELPER=1", "_CCMORPH_DIR=" + state, "_CCMORPH_PROFILE_DIRS=" + profiles, "_CCMORPH_LIBEXEC_DIR=" + libexec, "_CCMORPH_LOG=" + os.DevNull, "HOME=" + state}, extra...)
}
func serveTestHTTP(t *testing.T, ln net.Listener, h http.Handler) {
	t.Helper()
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			_ = srv.Close()
		}
		_ = ln.Close()
	})
}

type sigRun struct {
	helper, phase, absent, absentPID, glob, forbidStderr string
	env, pidFiles                                        []string
	ready                                                <-chan struct{}
	setup                                                func(*exec.Cmd)
	wantSig                                              bool
}

func runSignalCase(t *testing.T, tc sigRun, sig syscall.Signal, pgrp bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+tc.helper+"$")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), tc.env...)
	if tc.setup != nil {
		tc.setup(cmd)
	}
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	must(t, cmd.Start())
	done, reaped := make(chan error, 1), make(chan struct{})
	go func() { defer close(reaped); done <- cmd.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-reaped })
	if tc.ready != nil {
		select {
		case <-tc.ready:
		case err := <-done:
			t.Fatalf("subprocess exited before ready during %s (err=%v): %s", tc.phase, err, stderr.String())
		case <-time.After(15 * time.Second):
			t.Fatalf("subprocess not ready during %s: %s", tc.phase, stderr.String())
		}
	}
	pids := make([]int, len(tc.pidFiles))
	for i, f := range tc.pidFiles {
		pids[i] = waitForPIDFile(t, f, done, &stderr)
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	target := cmd.Process.Pid
	if pgrp {
		target = -target
	}
	must(t, syscall.Kill(target, sig))
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("process did not exit on %v (pgrp=%v) during %s; stderr=%s", sig, pgrp, tc.phase, stderr.String())
	}
	if tc.wantSig {
		assertSignaled(t, err, sig, stderr.String())
	} else if err == nil {
		t.Fatalf("expected non-zero exit on %v during %s", sig, tc.phase)
	}
	if tc.forbidStderr != "" && strings.Contains(stderr.String(), tc.forbidStderr) {
		t.Fatalf("unexpected %q in stderr:\n%s", tc.forbidStderr, stderr.String())
	}
	for _, pid := range pids {
		assertProcessGone(t, pid, tc.phase)
	}
	if tc.absent != "" {
		if _, err := os.Stat(tc.absent); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected %s left on disk (%s): err=%v", tc.absent, tc.phase, err)
		}
	}
	if tc.absentPID != "" {
		if b, err := os.ReadFile(tc.absentPID); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			t.Fatalf("claude started after %v cancelled %s (pid=%s)", sig, tc.phase, strings.TrimSpace(string(b)))
		}
	}
	if tc.glob != "" {
		if left, err := filepath.Glob(tc.glob); err != nil || len(left) != 0 {
			t.Fatalf("unexpected %s left behind (err=%v): %v", tc.phase, err, left)
		}
	}
}

func forEachSignalTarget(t *testing.T, prefix string, fn func(*testing.T, syscall.Signal, bool)) {
	for _, pgrp := range []bool{false, true} {
		name := "pid/"
		if pgrp {
			name = "pgrp/"
		}
		for _, sig := range allLaunchSignals {
			t.Run(prefix+name+sig.String(), func(t *testing.T) { t.Parallel(); fn(t, sig, pgrp) })
		}
	}
}

func TestLaunchMainSIGINTCancelsBlockedDaemonLease(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ccm-sig-")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	for _, tc := range []struct {
		name, state string
		fallback    bool
	}{{"short", root, false}, {"long", filepath.Join(root, strings.Repeat("state", 20)), true}} {
		t.Run(tc.name, func(t *testing.T) {
			gwLn, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			serveTestHTTP(t, gwLn, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
				}
			}))
			profiles, libexec := filepath.Join(tc.state, "profiles"), filepath.Join(t.TempDir(), "libexec")
			conf := "type=apikey\nbase_url=http://" + gwLn.Addr().String() + "\napi_key=sk-test\n"
			mustWrite(t, filepath.Join(tc.state, "siggw.conf"), conf, 0o600)
			mustWrite(t, filepath.Join(profiles, "siggw", ".claude.json"), `{"customApiKeyResponses":{"approved":["sk-test"],"rejected":[]}}`, 0o600)
			sockPath := daemonclient.DaemonSocketPath(tc.state)
			real, err := filepath.EvalSymlinks(tc.state)
			must(t, err)
			if direct := filepath.Join(real, "run", "daemon.sock"); (len(direct) > 95) != tc.fallback || (sockPath != direct) != tc.fallback {
				t.Fatalf("socket %q for direct path %q: want fallback=%v", sockPath, direct, tc.fallback)
			}
			mustMkdirs(t, filepath.Dir(sockPath))
			ln, err := net.Listen("unix", sockPath)
			must(t, err)
			inLease, release := make(chan struct{}, 1), make(chan struct{})
			serveTestHTTP(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					_ = json.NewEncoder(w).Encode(daemonclient.DaemonHealth{PID: os.Getpid(), Version: Version})
				case "/lease":
					select {
					case inLease <- struct{}{}:
					default:
					}
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			}))
			t.Cleanup(func() { close(release) })
			mustWrite(t, coreBin(libexec), "#!/bin/sh\nexit 0\n", 0o755)
			runSignalCase(t, sigRun{
				helper: "TestLaunchMainSIGINTSubprocess", phase: "/lease", wantSig: true, ready: inLease, forbidStderr: "Check the route:",
				env: signalEnv(tc.state, profiles, libexec), setup: func(c *exec.Cmd) { vouchHome(t, c, tc.state) },
			}, syscall.SIGINT, false)
		})
	}
}

func TestSignalStopsUnrecordedProviderBridge(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []string
	}{{"launch/", nil}, {"route_env/", []string{"CCMORPH_ROUTE_ENV_HELPER=1"}}} {
		forEachSignalTarget(t, tc.name, func(t *testing.T, sig syscall.Signal, pgrp bool) {
			state := t.TempDir()
			tmpRoot, profiles, libexec := filepath.Join(state, "tmp"), filepath.Join(state, "profiles"), filepath.Join(state, "libexec")
			mustMkdirs(t, tmpRoot, filepath.Join(profiles, "sigprov"), filepath.Join(state, "auth", "sigprov"))
			pidFile, driverBin := filepath.Join(state, "bridge.pid"), filepath.Join(state, "fake-driver")
			mustWrite(t, driverBin, "#!/bin/sh\necho $$ > "+paths.ShellSingleQuote(pidFile)+"\nexec sleep 30\n", 0o755)
			mustWrite(t, filepath.Join(state, "drivers", "sigprov.json"), `{"schema_version":1,"provider":"sigprov","name":"SigProv","binary":`+strconv.Quote(driverBin)+`,"uses_auth_dir":true,"start_args":["--tmp={{tmp}}"]}`, 0o600)
			mustWrite(t, filepath.Join(state, "sigprov.conf"), "type=provider\nprovider=sigprov\n", 0o600)
			mustWrite(t, coreBin(libexec), "#!/bin/sh\nexec env CCMORPH_SIGINT_HELPER=1 CCMORPH_BRIDGE_START_HELPER=1 "+paths.ShellSingleQuote(os.Args[0])+" -test.run=^TestLaunchMainSIGINTSubprocess$ -- \"$@\"\n", 0o755)
			runSignalCase(t, sigRun{
				helper: "TestLaunchMainSIGINTSubprocess", phase: "bridge-start", wantSig: true,
				env:      append(signalEnv(state, profiles, libexec, "CCMORPH_TEST_PROFILE=sigprov", "TMPDIR="+tmpRoot), tc.extra...),
				pidFiles: []string{pidFile}, absent: filepath.Join(state, "auth", ".sigprov.bridge"), glob: filepath.Join(tmpRoot, "ccmorph-bridge-*"),
			}, sig, pgrp)
		})
	}
}

func TestSignalStopsPrelaunchAndPrepareHooks(t *testing.T) {
	for _, tc := range []struct {
		name, profile, absent string
		prelaunch             bool
		extra                 []string
	}{
		{"launch/prepare_cmd/", "sigprep", "claude", false, nil}, {"launch/prelaunch/", "sigpre", "claude", true, nil},
		{"env/prelaunch/", "sigpre", "", true, []string{"CCMORPH_ENV_HELPER=1"}}, {"use/prepare_cmd/", "useprep", "active", false, []string{"CCMORPH_USE_HELPER=1"}},
	} {
		forEachSignalTarget(t, tc.name, func(t *testing.T, sig syscall.Signal, pgrp bool) {
			state := t.TempDir()
			profiles, libexec := filepath.Join(state, "profiles"), filepath.Join(state, "libexec")
			mustMkdirs(t, filepath.Join(profiles, tc.profile))
			hookPIDFile, childPIDFile, claudePIDFile := filepath.Join(state, "hook.pid"), filepath.Join(state, "child.pid"), filepath.Join(state, "claude.pid")
			hookCmd := "sleep 30 & echo $! > " + paths.ShellSingleQuote(childPIDFile) + "; echo $$ > " + paths.ShellSingleQuote(hookPIDFile) + "; wait"
			mustWrite(t, coreBin(libexec), "#!/bin/sh\necho $$ > "+paths.ShellSingleQuote(claudePIDFile)+"\nexec sleep 30\n", 0o755)
			env, phase := append(signalEnv(state, profiles, libexec, "CCMORPH_TEST_PROFILE="+tc.profile), tc.extra...), "prepare_cmd"
			if tc.prelaunch {
				phase = "prelaunch"
				hookBin := filepath.Join(state, "prelaunch-hook")
				mustWrite(t, hookBin, "#!/bin/sh\n"+hookCmd+"\n", 0o755)
				mustWrite(t, filepath.Join(state, tc.profile+".conf"), "type=token\ntoken=tok-test\n", 0o600)
				env = append(env, "CCMORPH_PRELAUNCH="+hookBin)
			} else {
				conf := "type=apikey\nbase_url=http://127.0.0.1:9\napi_key=sk-test\nprepare_cmd=" + hookCmd + "\n"
				mustWrite(t, filepath.Join(state, tc.profile+".conf"), conf, 0o600)
			}
			run := sigRun{helper: "TestLaunchMainSIGINTSubprocess", phase: phase, wantSig: true, env: env, pidFiles: []string{hookPIDFile, childPIDFile}}
			if tc.absent == "claude" {
				run.absentPID = claudePIDFile
			} else if tc.absent == "active" {
				run.absent = filepath.Join(state, "active")
			}
			runSignalCase(t, run, sig, pgrp)
		})
	}
}
