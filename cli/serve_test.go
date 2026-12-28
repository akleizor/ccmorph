package cli

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util"
)

// requireUnixSocket skips a test whose subject must bind a private Unix socket,
// but only on the sandbox's permission refusal (same policy as util's
// requireLoopback for #611): EPERM or EACCES at bind is a stable environment
// fact and gets one loud skip; every other listen error stays a visible failure.
func requireUnixSocket(t *testing.T) {
	t.Helper()
	// Probe in a fresh short directory: t.TempDir() names the test in the path,
	// and a long name alone can outgrow macOS's 104-byte sun_path.
	dir, err := os.MkdirTemp("", "sockprobe")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "p.sock"))
	if err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) && (errno == syscall.EPERM || errno == syscall.EACCES) {
			t.Skip("SKIP: unix socket bind denied in this sandbox (runs in CI)")
		}
		t.Fatalf("unix socket probe failed: %v", err)
	}
	l.Close()
}

// GH-2208: after a client drains it, a supervised `ccmorph serve` must exit on
// its own with code 0 once its leases finish, so the supervisor
// (launchd/systemd KeepAlive) respawns it on the upgraded binary. Before this,
// serve stayed parked in its select after the drain completed, and the client
// fell through to spawning a competing unsupervised daemon.
func TestServeExitsAfterDrainWhenIdle(t *testing.T) {
	requireUnixSocket(t)
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(t.TempDir(), "serve.token")
	if err := os.WriteFile(tokFile, []byte("drain-token-2208\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	l := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- l.serveIO([]string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
		pw.Close()
	}()
	exited := false
	defer func() {
		if !exited {
			close(stopCh)
			<-done
		}
	}()

	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY: %v stderr=%q", err, stderr.String())
	}
	if !strings.HasPrefix(readyLine, "READY pid=") {
		t.Fatalf("unexpected READY line: %q", readyLine)
	}

	sock := util.DaemonSocketPath(state)
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := util.ProbeDaemonHealth(sock)
		if err == nil && h.Supervised && !h.Draining {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("supervised control socket never came up (last probe health=%+v err=%v) stderr=%q", h, err, stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := util.SendDaemonDrain(sock); err != nil {
		t.Fatalf("SendDaemonDrain: %v", err)
	}
	select {
	case rc := <-done:
		exited = true
		if rc != 0 {
			t.Fatalf("serve exited %d after drain, want 0; stderr=%q", rc, stderr.String())
		}
	case <-time.After(2 * time.Second): // strictly under supervisedRestartGrace (2.5s)
		t.Fatal("supervised serve did not exit on its own after the drain completed")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("drained serve left its socket %s behind", sock)
	}
}

func TestServeHelpAnswersWithoutProvisioningState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "missing-state")
	l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "missing-profiles")}
	out, errText, rc := dispatchOutput(t, l, "serve", "--help")
	if rc != 0 {
		t.Fatalf("serve --help rc=%d stderr=%q", rc, errText)
	}
	if !strings.HasPrefix(out, "Usage: ccmorph serve ") {
		t.Fatalf("serve --help stdout=%q", out)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("serve --help provisioned state dir %s", state)
	}
}

func TestServeEndToEndAndConfReload(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	tokFile := filepath.Join(t.TempDir(), "gw.token")
	if err := os.WriteFile(tokFile, []byte("test-gw-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	// Use a token profile pointed at our local test server via anthropicURL swap
	// so we exercise the real cli resolver without spawning external adapters.
	oldAnthropic := anthropicURL
	upURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	anthropicURL = upURL
	defer func() { anthropicURL = oldAnthropic }()

	confPath := filepath.Join(state, "tokprof.conf")
	writeConf := func(tok string) {
		t.Helper()
		if err := os.WriteFile(confPath, []byte("type=token\ntoken="+tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Ensure mtime advances on fast filesystems so confStamp changes deterministically.
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(confPath, future, future)
	}
	writeConf("sk-ant-oat01-first-token-aaaaaaaaaaaaaaaaaaaa")

	l := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- l.serveIO([]string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
		pw.Close()
	}()

	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY line: %v (stderr=%q)", err, stderr.String())
	}
	if !strings.HasPrefix(readyLine, "READY pid=") {
		t.Fatalf("unexpected READY line: %q", readyLine)
	}
	_, addr, ok := strings.Cut(strings.TrimSpace(readyLine), "addr=")
	if !ok || addr == "" {
		t.Fatalf("missing addr in READY line: %q", readyLine)
	}

	call := func(path string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+path, strings.NewReader(`{"model":"claude-sonnet-5-5"}`))
		req.Header.Set("Authorization", "Bearer test-gw-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Initial token resolves and forwards cleanly.
	if st := call("/p/tokprof/v1/messages"); st != http.StatusOK {
		t.Fatalf("first call status=%d stderr=%q", st, stderr.String())
	}
	if gotAuth != "Bearer sk-ant-oat01-first-token-aaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("gotAuth=%q", gotAuth)
	}

	// Editing tokprof.conf on disk reloads immediately without restarting serve.
	writeConf("sk-ant-oat01-second-token-bbbbbbbbbbbbbbbbbbb")
	if st := call("/p/tokprof/v1/messages"); st != http.StatusOK {
		t.Fatalf("reload call status=%d", st)
	}
	if gotAuth != "Bearer sk-ant-oat01-second-token-bbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("reloaded gotAuth=%q", gotAuth)
	}

	// Deleting tokprof.conf evicts the cached target and returns 404.
	if err := os.Remove(confPath); err != nil {
		t.Fatal(err)
	}
	if st := call("/p/tokprof/v1/messages"); st != http.StatusNotFound {
		t.Fatalf("deleted profile status=%d, want 404", st)
	}

	close(stopCh)
	if rc := <-done; rc != 0 {
		t.Fatalf("serve exit code=%d stderr=%q", rc, stderr.String())
	}
}

func TestTargetReloadDefersReleaseWhileRequestInFlight(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	confPath := filepath.Join(state, "tokprof.conf")
	writeConf := func(tok string, offset time.Duration) {
		t.Helper()
		if err := os.WriteFile(confPath, []byte("type=token\ntoken="+tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Add(offset)
		_ = os.Chtimes(confPath, ts, ts)
	}
	writeConf("tok-v1", 0)

	l := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	h := &agentHop{targets: map[string]*target{}}
	defer h.stop()
	resolve := h.resolver(l)
	pick := agentproxy.Pick{Word: "tokprof", Model: "claude-sonnet-5-5", Strict: true}

	t1, err := resolve(pick)
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if t1.Release == nil {
		t.Fatal("expected non-nil Target.Release")
	}

	// Capture the underlying target entry for v1 before rewriting conf.
	h.mu.Lock()
	e1 := h.targets["tokprof"]
	h.mu.Unlock()
	if e1 == nil || e1.inFlight != 1 {
		t.Fatalf("e1=%+v, want inFlight=1", e1)
	}

	// Edit conf and resolve again while request 1 is still in flight.
	writeConf("tok-v2", 3*time.Second)
	t2, err := resolve(pick)
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	if t2.OAuth != "tok-v2" {
		t.Fatalf("t2.OAuth = %q, want tok-v2", t2.OAuth)
	}

	// e1 is evicted, but must NOT be released while request 1 is still in flight.
	h.mu.Lock()
	evicted, released, inFlight := e1.evicted, e1.released, e1.inFlight
	h.mu.Unlock()
	if !evicted || released || inFlight != 1 {
		t.Fatalf("while request 1 active: evicted=%v released=%v inFlight=%d, want true/false/1", evicted, released, inFlight)
	}

	// Once request 1 finishes and calls Release, e1's holds detach immediately.
	t1.Release()
	h.mu.Lock()
	released, inFlight = e1.released, e1.inFlight
	h.mu.Unlock()
	if !released || inFlight != 0 {
		t.Fatalf("after request 1 release: released=%v inFlight=%d, want true/0", released, inFlight)
	}
	t2.Release()
}
