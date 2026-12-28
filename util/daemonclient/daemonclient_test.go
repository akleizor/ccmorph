package daemonclient

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
)

func startFakeDaemonUnixServer(t *testing.T, state string, leaseHandler http.HandlerFunc) func() {
	t.Helper()
	sockPath := DaemonSocketPath(state)
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(DaemonHealth{
			PID:        os.Getpid(),
			Binary:     bridge.CurrentCoreIdentity(),
			ProxyEnv:   AmbientProxyFingerprint(),
			Supervised: true,
		})
	})
	mux.HandleFunc("/lease", leaseHandler)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}
}

func TestDaemonAcquireLeaseRetriesOn503Draining(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Ccmorph-Draining", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("{\"error\":\"daemon draining\",\"draining\":true}\n"))
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(LeaseResponse{OK: true, PID: os.Getpid(), Port: "45555"})
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	})
	defer stop()

	var errBuf bytes.Buffer
	lease, ok := AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 9001, &errBuf)
	if !ok {
		t.Fatalf("AcquireDaemonLease failed after draining retries: err=%q", errBuf.String())
	}
	defer lease.Close()
	if lease.Port != "45555" {
		t.Fatalf("lease.Port = %q, want 45555", lease.Port)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("lease attempts = %d, want 3", got)
	}
}

func TestDaemonAcquireLeaseStopsAfterBoundedDrainingRetries(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Ccmorph-Draining", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("{\"error\":\"daemon draining\",\"draining\":true}\n"))
	})
	defer stop()

	var errBuf bytes.Buffer
	lease, ok := AcquireDaemonLease("", state, profiles, "gw", "m1", "session", 9002, &errBuf)
	if ok {
		lease.Close()
		t.Fatal("expected AcquireDaemonLease to fail when daemon keeps draining")
	}
	if got := attempts.Load(); got != 5 {
		t.Fatalf("lease attempts = %d, want bounded 5", got)
	}
	if !strings.Contains(errBuf.String(), "daemon draining") {
		t.Fatalf("expected draining error message, got %q", errBuf.String())
	}
}

func TestDaemonEnsureRunningPassesLockFDToChild(t *testing.T) {
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}

	outFile := filepath.Join(t.TempDir(), "lockfd.out")
	script := filepath.Join(t.TempDir(), "fake-core")
	body := "#!/bin/sh\n" +
		"fd=\"$" + DaemonLockFDEnv + "\"\n" +
		"open=no\n" +
		"if [ -n \"$fd\" ] && [ -e \"/dev/fd/$fd\" ]; then open=yes; fi\n" +
		"printf '%s:%s' \"$fd\" \"$open\" > '" + outFile + "'\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := EnsureDaemonRunning(script, state, profiles)
	if err == nil {
		t.Fatal("expected EnsureDaemonRunning to fail because fake-core exits 1")
	}
	raw, readErr := os.ReadFile(outFile)
	if readErr != nil {
		t.Fatalf("fake-core did not write output: %v (EnsureDaemonRunning err=%v)", readErr, err)
	}
	if got := strings.TrimSpace(string(raw)); got != "3:yes" {
		t.Fatalf("child observed %q, want 3:yes", got)
	}
}
