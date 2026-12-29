package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/daemonclient"
)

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
		l.session.signals(sigs, stop, sigExit)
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
	os.Exit(Main([]string{"-a", "siggw", "--model", "m1", "-p", "hi"}))
}

func TestLaunchMainSIGINTCancelsBlockedDaemonLease(t *testing.T) {
	state, err := os.MkdirTemp("", "sigint")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })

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
	var stderr bytes.Buffer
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
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("subprocess did not reach /lease in time: %s", stderr.String())
	}

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("send SIGINT: %v", err)
	}

	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if err == nil {
			t.Fatalf("subprocess exited 0 after SIGINT; stderr=%s", stderr.String())
		}
		if ee, ok := err.(*exec.ExitError); ok {
			exitErr = ee
		}
		if exitErr == nil {
			t.Fatalf("unexpected wait error: %v", err)
		}
		ws, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok {
			t.Fatalf("unexpected WaitStatus type: %T", exitErr.Sys())
		}
		if !(ws.Signaled() && ws.Signal() == syscall.SIGINT) && ws.ExitStatus() != 128+int(syscall.SIGINT) {
			t.Fatalf("unexpected termination status after SIGINT: signaled=%v sig=%v exit=%d stderr=%s",
				ws.Signaled(), ws.Signal(), ws.ExitStatus(), stderr.String())
		}
		if strings.Contains(stderr.String(), "Check the route:") {
			t.Fatalf("cancelled launch printed misleading route hint:\n%s", stderr.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("launch ignored SIGINT while blocked on /lease; stderr=%s", stderr.String())
	}
}
