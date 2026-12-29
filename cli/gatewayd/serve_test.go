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
	"testing"
	"testing/synctest"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/proc"
)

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

	upURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	confPath := filepath.Join(state, "tokprof.conf")
	writeConf := func(tok string) {
		t.Helper()
		if err := os.WriteFile(confPath, []byte("type=token\ntoken="+tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(confPath, future, future)
	}
	writeConf("sk-ant-oat01-first-token-aaaaaaaaaaaaaaaaaaaa")

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- serveIO(ServerConfig{StateDir: state, ProfileDirs: profiles, Core: filepath.Join(t.TempDir(), "ccmorph-core"), AnthropicBase: upURL}, []string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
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

	if st := call("/p/tokprof/v1/messages"); st != http.StatusOK {
		t.Fatalf("first call status=%d stderr=%q", st, stderr.String())
	}
	if gotAuth != "Bearer sk-ant-oat01-first-token-aaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("gotAuth=%q", gotAuth)
	}

	writeConf("sk-ant-oat01-second-token-bbbbbbbbbbbbbbbbbbb")
	if st := call("/p/tokprof/v1/messages"); st != http.StatusOK {
		t.Fatalf("reload call status=%d", st)
	}
	if gotAuth != "Bearer sk-ant-oat01-second-token-bbbbbbbbbbbbbbbbbbb" {
		t.Fatalf("reloaded gotAuth=%q", gotAuth)
	}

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

	upURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(state, "tokprof.conf"), []byte("type=token\ntoken=tok-live\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pr1, pw1 := io.Pipe()
	var stderr1 bytes.Buffer
	stopCh1 := make(chan struct{})
	done1 := make(chan int, 1)
	go func() {
		done1 <- serveIO(ServerConfig{StateDir: state, ProfileDirs: profiles, Core: filepath.Join(t.TempDir(), "ccmorph-core"), AnthropicBase: upURL, coreID: "0.6.72|1000|aaaa1111"}, []string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw1, &stderr1, stopCh1)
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

	var stdout2, stderr2 bytes.Buffer
	rc2 := serveIO(ServerConfig{StateDir: state, ProfileDirs: profiles, Core: filepath.Join(t.TempDir(), "ccmorph-core"), coreID: "0.6.73|2000|bbbb2222"}, []string{"--listen", addr, "--token-file", tokFile}, &stdout2, &stderr2, nil)
	if rc2 == 0 {
		t.Fatalf("expected second ServeIO on taken port %s to fail, got rc=0", addr)
	}

	hAfter, err := daemonclient.ProbeDaemonHealth(sockPath)
	if err != nil {
		t.Fatalf("first daemon control socket broken after port conflict: %v", err)
	}
	if hAfter.Binary != "0.6.72|1000|aaaa1111" || hAfter.Draining {
		t.Fatalf("first daemon altered after port conflict: %+v", hAfter)
	}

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

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	stopCh := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- ServeIO(state, profiles, filepath.Join(t.TempDir(), "ccmorph-core"), testCoreVersion, []string{"--listen", "127.0.0.1:0", "--token-file", tokFile}, pw, &stderr, stopCh)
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
		t.Fatal("ServeIO did not exit promptly after daemon drained/closed")
	}

	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err == nil {
		conn.Close()
		t.Fatalf("gateway listener %s still accepting connections after ServeIO exited", addr)
	}
}

func TestServeArgValidationAndParentWatch(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	emptyTok := filepath.Join(t.TempDir(), "empty.token")
	_ = os.WriteFile(emptyTok, []byte("  \n"), 0o600)

	for _, tc := range []struct {
		name string
		args []string
		want int
		msg  string
	}{
		{"unknown flag", []string{"--bogus"}, 2, "flag provided"},
		{"unexpected arg", []string{"extra"}, 2, "unexpected argument"},
		{"negative parent-pid", []string{"--parent-pid", "-1"}, 2, "must be non-negative"},
		{"missing token-file", []string{"--token-file", filepath.Join(state, "nope")}, 1, "read --token-file"},
		{"empty token-file", []string{"--token-file", emptyTok}, 1, "--token-file is empty"},
		{"invalid profile name", []string{"--no-auth", "--profiles", "../bad"}, 2, "invalid profile name"},
		{"empty profiles list", []string{"--no-auth", "--profiles", " , , "}, 2, "named no profiles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			rc := ServeIO(state, profiles, "", testCoreVersion, tc.args, &stdout, &stderr, nil)
			if rc != tc.want || !strings.Contains(stderr.String(), tc.msg) {
				t.Fatalf("rc=%d stderr=%q, want rc=%d containing %q", rc, stderr.String(), tc.want, tc.msg)
			}
		})
	}

	// Valid --profiles allowlist + --parent-pid exits cleanly when parent vanishes.
	parent := exec.Command("sleep", "60")
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	parentPID := parent.Process.Pid
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- ServeIO(t.TempDir(), t.TempDir(), "", testCoreVersion, []string{
			"--listen", "127.0.0.1:0", "--no-auth", "--profiles", "gw, ,other", "--parent-pid", strconv.Itoa(parentPID),
		}, pw, &stderr, nil)
		pw.Close()
	}()
	if _, err := bufio.NewReader(pr).ReadString('\n'); err != nil {
		_ = parent.Process.Kill()
		_ = parent.Wait()
		t.Fatalf("read READY: %v stderr=%q", err, stderr.String())
	}
	_ = parent.Process.Kill()
	_ = parent.Wait()
	select {
	case rc := <-done:
		if rc != 0 {
			t.Fatalf("ServeIO after parent exit rc=%d stderr=%q", rc, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeIO did not exit after parent PID disappeared")
	}
}

func TestServeParentWatchRejectsInaccessiblePID1(t *testing.T) {
	if proc.Probe(1) == proc.Alive {
		t.Skip("PID 1 is signalable in this environment")
	}
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		gone := watchParentPID(1, stop)
		synctest.Wait()
		select {
		case <-gone:
		default:
			t.Fatal("gateway did not request shutdown on the first parent check")
		}
	})
}

// Replacing a provider profile while its SSE response is open must not drop
// the old bridge's real process-shared hold. Wait for the HTTP handler's
// release callback, rather than guessing when the stream finished.
func TestProviderStreamKeepsBridgeThroughConfReload(t *testing.T) {
	state, bin := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "auth", "prov"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeGatewayConf(t, state, "prov", "type=provider\nprovider=antigravity\n")
	started := make(chan struct{})
	finish := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "bridge-key" {
			t.Error("provider request did not use its bridge key")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-finish:
			fmt.Fprint(w, "event: message_stop\ndata: {}\n\n")
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(upstream.Close)
	_, port, err := net.SplitHostPort(upstream.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	core := filepath.Join(bin, "ccmorph-core")
	script := fmt.Sprintf("#!/bin/sh\n[ \"$2\" = bridge-start ] || exit 1\nprintf 'PID=%%s\\nPORT=%%s\\nKEY=bridge-key\\nTMPDIR=%%s\\n' %d %s '%s'\n", os.Getpid(), port, tmp)
	if err := os.WriteFile(core, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	ds := NewServer(ServerConfig{StateDir: state, Core: core})
	t.Cleanup(ds.Close)
	released := make(chan struct{})
	gw, err := agentproxy.StartGateway(agentproxy.GatewayOptions{
		AllowUnauthenticated: true,
		Resolve: func(p agentproxy.Pick) (agentproxy.Target, error) {
			target, err := ds.resolveTarget(p)
			if err == nil {
				release := target.Release
				target.Release = func() { release(); close(released) }
			}
			return target, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gw.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), daemonShutdownTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+gw.Addr()+"/p/prov/v1/messages", strings.NewReader(`{"model":"example","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("provider response: %s", resp.Status)
	}
	<-started
	if bridge.BridgeHoldersFree(tmp) {
		t.Fatal("stream started without holding the provider bridge")
	}

	writeGatewayConf(t, state, "prov", "type=token\ntoken=replacement-token\n")
	next, err := ds.resolveTarget(agentproxy.Pick{Word: "prov"})
	if err != nil || next.OAuth != "replacement-token" {
		t.Fatalf("reload did not resolve new profile: %v", err)
	}
	next.Release()
	if bridge.BridgeHoldersFree(tmp) {
		t.Fatal("conf reload released the old bridge during the stream")
	}
	ds.Close()
	if bridge.BridgeHoldersFree(tmp) {
		t.Fatal("server close released the old bridge during the stream")
	}
	close(finish)
	if body, err := io.ReadAll(resp.Body); err != nil || !bytes.Contains(body, []byte("event: message_stop")) {
		t.Fatalf("stream did not finish: %q, %v", body, err)
	}
	select {
	case <-released:
	case <-ctx.Done():
		t.Fatal("stream completed without releasing its target")
	}
	if !bridge.BridgeHoldersFree(tmp) {
		t.Fatal("stream finished but the old bridge is still held")
	}
}

func TestParentWatchRejectsReusedPID(t *testing.T) {
	pid := os.Getpid()
	start, ok := proc.StartToken(pid)
	if !ok || start == "" {
		t.Fatal("own PID has no start token")
	}
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		gone := watchParentPIDWithStart(pid, stop, func(readPID int) (string, bool) {
			if readPID != pid {
				t.Errorf("read start token for %d, want %d", readPID, pid)
			}
			// No watcher goroutine exists until the capture returns. Simulate the
			// PID being reused before its first liveness check.
			captured := start
			start += "-replacement"
			return captured, true
		})
		synctest.Wait()
		select {
		case <-gone:
		default:
			t.Fatal("gateway did not stop after the parent start token changed")
		}
	})
}
