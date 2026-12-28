package cli

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/daemonclient"
)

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

func TestServePortTakenLeavesExistingDaemonAlive(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	tokFile := filepath.Join(t.TempDir(), "gw.token")
	if err := os.WriteFile(tokFile, []byte("test-gw-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	oldAnthropic := anthropicURL
	upURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	anthropicURL = upURL
	defer func() { anthropicURL = oldAnthropic }()

	if err := os.WriteFile(filepath.Join(state, "tokprof.conf"), []byte("type=token\ntoken=tok-live\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldCoreID := daemonCoreID
	t.Cleanup(func() { daemonCoreID = oldCoreID })
	daemonCoreID = func() string { return "0.6.72|1000|aaaa1111" }

	l1 := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	pr1, pw1 := io.Pipe()
	var stderr1 bytes.Buffer
	stopCh1 := make(chan struct{})
	done1 := make(chan int, 1)
	go func() {
		done1 <- l1.serveIO([]string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw1, &stderr1, stopCh1)
		pw1.Close()
	}()
	defer func() {
		close(stopCh1)
		<-done1
	}()

	readyLine, err := bufio.NewReader(pr1).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY: %v stderr=%q", err, stderr1.String())
	}
	_, addr, ok := strings.Cut(strings.TrimSpace(readyLine), "addr=")
	if !ok || addr == "" {
		t.Fatalf("missing addr in READY line: %q", readyLine)
	}

	sockPath := daemonclient.DaemonSocketPath(state)
	h1, err := daemonclient.ProbeDaemonHealth(sockPath)
	if err != nil {
		t.Fatalf("first daemon health before conflict: %v", err)
	}
	if h1.Binary != "0.6.72|1000|aaaa1111" || h1.Draining {
		t.Fatalf("unexpected first daemon health: %+v", h1)
	}

	// Second serve with a DIFFERENT binID tries to bind the already-taken port.
	// Because StartGateway runs before StartControl, it must fail immediately
	// without draining or clobbering the first daemon's control socket.
	daemonCoreID = func() string { return "0.6.73|2000|bbbb2222" }
	l2 := &launcher{dir: state, profileDirs: profiles, libexec: t.TempDir()}
	var stdout2, stderr2 bytes.Buffer
	rc2 := l2.serveIO([]string{"--listen", addr, "--token-file", tokFile}, &stdout2, &stderr2, nil)
	if rc2 == 0 {
		t.Fatalf("expected second serveIO on taken port %s to fail, got rc=0", addr)
	}

	// First daemon's control socket must remain healthy and un-drained.
	hAfter, err := daemonclient.ProbeDaemonHealth(sockPath)
	if err != nil {
		t.Fatalf("first daemon control socket broken after port conflict: %v", err)
	}
	if hAfter.Binary != "0.6.72|1000|aaaa1111" || hAfter.Draining {
		t.Fatalf("first daemon altered after port conflict: %+v", hAfter)
	}

	// First daemon's HTTP gateway and profile resolution must still work.
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/p/tokprof/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5"}`))
	req.Header.Set("Authorization", "Bearer test-gw-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("gateway request to first serve failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gateway status=%d, want 200 (stderr1=%q)", resp.StatusCode, stderr1.String())
	}
}

func TestServeExitsWhenDaemonDone(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	tokFile := filepath.Join(t.TempDir(), "gw.token")
	if err := os.WriteFile(tokFile, []byte("test-gw-token\n"), 0o600); err != nil {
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

	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		close(stopCh)
		t.Fatalf("read READY: %v stderr=%q", err, stderr.String())
	}
	_, addr, ok := strings.Cut(strings.TrimSpace(readyLine), "addr=")
	if !ok || addr == "" {
		close(stopCh)
		t.Fatalf("missing addr in READY line: %q", readyLine)
	}

	// Draining the zero-lease daemon closes ds.Done(), which must cause serveIO
	// to close gw and return non-zero promptly without closing stopCh.
	if err := daemonclient.SendDaemonDrain(daemonclient.DaemonSocketPath(state)); err != nil {
		close(stopCh)
		t.Fatalf("SendDaemonDrain: %v", err)
	}

	select {
	case rc := <-done:
		if rc == 0 {
			t.Fatalf("expected non-zero exit when daemon closes, got rc=0 (stderr=%q)", stderr.String())
		}
	case <-time.After(2 * time.Second):
		close(stopCh)
		<-done
		t.Fatal("serveIO did not exit promptly after daemon drained/closed")
	}

	// Gateway TCP listener must be closed once serveIO returns.
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatalf("gateway listener %s still accepting connections after serveIO exited", addr)
	}
}
