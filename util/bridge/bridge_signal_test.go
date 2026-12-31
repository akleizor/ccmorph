package bridge

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func failOn(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Re-exec entry for the four-signal cleanup test: the banner spawns a process group that must die with the bridge.
func TestBridgeStartBannerSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_BRIDGE_BANNER_SIGNAL") != "1" {
		return
	}
	readyFile := os.Getenv("CCMORPH_TEST_READY_FILE")
	hooks := GatewayHooks{Banner: func(ctx context.Context, _ string) string {
		cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 300 & echo $! > "$1"; wait`, "_", readyFile+".child")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
		cmd.WaitDelay = time.Second
		if err := cmd.Start(); err != nil {
			return ""
		}
		_ = os.WriteFile(readyFile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600)
		_ = cmd.Wait()
		return ""
	}}
	var out, errw bytes.Buffer
	args := []string{"p", "/bin/true", os.Getenv("CCMORPH_TEST_AUTH_DIR"), os.Getenv("CCMORPH_TEST_LOG_PATH")}
	os.Exit(NewBridgeStartVerb(hooks)(args, nil, &out, &errw))
}

func TestBridgeStartCleansUpTempDirAndBannerChildOnAllFourSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			tmpRoot, authDir, readyFile := filepath.Join(root, "tmp"), filepath.Join(root, "state", "auth", "p"), filepath.Join(root, "ready")
			failOn(t, os.MkdirAll(tmpRoot, 0o700))
			failOn(t, os.MkdirAll(authDir, 0o700))
			cmd := exec.Command(os.Args[0], "-test.run=^TestBridgeStartBannerSignalHelper$")
			cmd.Env = append(os.Environ(), "CCMORPH_TEST_BRIDGE_BANNER_SIGNAL=1", "CCMORPH_TEST_READY_FILE="+readyFile,
				"CCMORPH_TEST_AUTH_DIR="+authDir, "CCMORPH_TEST_LOG_PATH="+filepath.Join(root, "bridge.log"), "TMPDIR="+tmpRoot)
			failOn(t, cmd.Start())
			done := make(chan error, 1)
			reaped := make(chan struct{})
			go func() { defer close(reaped); done <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-reaped })
			bannerPID, childPID := waitForPIDFile(t, readyFile, 5*time.Second), waitForPIDFile(t, readyFile+".child", 5*time.Second)
			failOn(t, syscall.Kill(cmd.Process.Pid, sig))
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("expected non-zero exit on %v", sig)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("bridgeStart hung after %v during banner read", sig)
			}
			entries, err := os.ReadDir(tmpRoot)
			if err != nil || len(entries) != 0 {
				t.Fatalf("temp dir leaked after %v: entries=%d err=%v", sig, len(entries), err)
			}
			waitForProcessGone(t, bannerPID, "banner shell", sig)
			waitForProcessGone(t, childPID, "banner grandchild", sig)
		})
	}
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func waitForProcessGone(t *testing.T, pid int, label string, sig syscall.Signal) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for proc.Probe(pid) != proc.Gone && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if proc.Probe(pid) != proc.Gone {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("%s pid %d still alive after %v", label, pid, sig)
	}
}

func TestBridgeDrainsDriverGroupAudit20D3(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		ready      bool
	}{
		{"stop after handoff", "wait", true},
		{"driver exits before readiness", "exit 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "helper.pid")
			cmd := exec.Command("sh", "-c", "trap '' TERM\nsleep 60 &\nprintf '%s\\n' \"$!\" > \"$1\"\n"+tc.tail, "_", pidFile)
			t.Cleanup(func() {
				if cmd.Process != nil {
					proc.DrainGroup(cmd.Process.Pid, 0)
				}
			})
			var errw bytes.Buffer
			b, ok, err := AcquireBridge(context.Background(), dir, "p", "", func() (string, string, string, string, bool) {
				rc := serveBridge("p", cmd, 1, "key", dir, filepath.Join(dir, "bridge.log"), StopWaitBudget,
					make(chan os.Signal), func() bool { _, serr := os.Stat(pidFile); return tc.ready && serr == nil },
					func(pid int) { bridgeStop(pid, "", "", 0) }, new(bytes.Buffer), &errw)
				if rc != 0 {
					return "", "", "", "", false
				}
				return strconv.Itoa(cmd.Process.Pid), "1", "key", dir, true
			})
			helperPID := waitForPIDFile(t, pidFile, time.Second)
			if tc.ready {
				if !ok || err != nil {
					t.Fatalf("AcquireBridge: ok=%v, err=%v, stderr=%s", ok, err, &errw)
				}
				defer b.ReleaseContext(t.Context(), "")
				bridgeStop(cmd.Process.Pid, "", "", 100*time.Millisecond)
			} else if ok || err != ErrBridgeNotStarted || !strings.Contains(errw.String(), "exited before becoming ready") {
				t.Fatalf("AcquireBridge: ok=%v, err=%v, stderr=%s; want driver exit before readiness", ok, err, &errw)
			}
			waitForProcessGone(t, cmd.Process.Pid, "bridge driver", syscall.SIGKILL)
			waitForProcessGone(t, helperPID, "bridge helper", syscall.SIGKILL)
		})
	}
}

func TestBinaryFileVersionKillsDescendantsAfterSuccessfulExit(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "core")
	failOn(t, os.WriteFile(bin, []byte("#!/bin/sh\nsleep 60 </dev/null >/dev/null 2>&1 &\nprintf '%s\\n' \"$!\" > \"$0.pid\"\nprintf 'ccmorph 1.2.3\\n'\n"), 0o700))
	version := BinaryFileVersion(bin)
	pid := waitForPIDFile(t, bin+".pid", time.Second)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	if version != "1.2.3" {
		t.Errorf("BinaryFileVersion = %q, want 1.2.3", version)
	}
	waitForProcessGone(t, pid, "version probe descendant", syscall.SIGKILL)
}

func TestCoreIdentityVersion(t *testing.T) {
	for _, tc := range []struct{ in, want string }{{"1.2.3-test", "1.2.3-test|"}, {"", DevelopmentVersion + "|"}} {
		if got := CurrentCoreIdentity(tc.in); !strings.HasPrefix(got, tc.want) {
			t.Fatalf("CurrentCoreIdentity(%q) = %q, want prefix %q", tc.in, got, tc.want)
		}
	}
}

func TestBridgePrereqProbeAndSanitize(t *testing.T) {
	binDir := t.TempDir()
	failOn(t, os.WriteFile(filepath.Join(binDir, "cliproxyapi"), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, want string
		setup      func(t *testing.T, dir string)
	}{
		{"missing auth dir", "no auth directory", func(t *testing.T, _ string) {}},
		{"symlinked auth dir", "symlink", func(t *testing.T, dir string) {
			failOn(t, os.MkdirAll(filepath.Join(dir, "auth"), 0o700))
			failOn(t, os.Symlink(t.TempDir(), filepath.Join(dir, "auth", "demo")))
		}},
		{"real auth dir", "", func(t *testing.T, dir string) { failOn(t, os.MkdirAll(filepath.Join(dir, "auth", "demo"), 0o700)) }},
		{"symlinked auth root", "symlink", func(t *testing.T, dir string) { failOn(t, os.Symlink(t.TempDir(), filepath.Join(dir, "auth"))) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			failOn(t, os.WriteFile(filepath.Join(dir, "demo.conf"), []byte("type=provider\nprovider=codex\n"), 0o600))
			tc.setup(t, dir)
			if why := BridgeRefusal(dir, "demo"); !strings.Contains(why, tc.want) {
				t.Fatalf("BridgeRefusal %s = %q, want substring %q", tc.name, why, tc.want)
			}
		})
	}
	if got := SanitizeAntigravityText("plain text"); got != "plain text" {
		t.Fatalf("SanitizeAntigravityText plain = %q", got)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"version":"1.0.0"}`))
	}))
	defer srv.Close()
	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")
	if coreID, ok := probeHealth(port); !ok || coreID != "1.0.0" {
		t.Fatalf("probeHealth(%s) = (%q, %v), want (1.0.0, true)", port, coreID, ok)
	}
	if _, ok := probeHealthPath(port, "/nope"); ok {
		t.Fatalf("probeHealthPath(/nope) = true, want false")
	}
}
