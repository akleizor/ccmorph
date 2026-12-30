package daemonclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

type fakeDaemonOpts struct {
	health   func(w http.ResponseWriter, r *http.Request)
	lease    http.HandlerFunc
	sessions http.HandlerFunc
	evict    http.HandlerFunc
	drain    http.HandlerFunc
}

func startFakeDaemon(t *testing.T, state string, opts fakeDaemonOpts) func() {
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
	if opts.health != nil {
		mux.HandleFunc("/health", opts.health)
	} else {
		mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(DaemonHealth{
				PID:        os.Getpid(),
				Binary:     bridge.CurrentCoreIdentity(""),
				ProxyEnv:   AmbientProxyFingerprint(),
				Supervised: true,
			})
		})
	}
	if opts.lease != nil {
		mux.HandleFunc("/lease", opts.lease)
	}
	if opts.sessions != nil {
		mux.HandleFunc("/sessions", opts.sessions)
	}
	if opts.evict != nil {
		mux.HandleFunc("/evict", opts.evict)
	}
	if opts.drain != nil {
		mux.HandleFunc("/drain", opts.drain)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.Remove(sockPath)
	}
}

func startFakeDaemonUnixServer(t *testing.T, state string, leaseHandler http.HandlerFunc) func() {
	t.Helper()
	return startFakeDaemon(t, state, fakeDaemonOpts{lease: leaseHandler})
}

func TestDaemonPathsAndLongSocketFallback(t *testing.T) {
	state := t.TempDir()
	if got := DaemonRecordPath(state); got != filepath.Join(state, "run", "daemon.json") {
		t.Fatalf("DaemonRecordPath=%q", got)
	}
	if got := DaemonLockPath(state); got != filepath.Join(state, "run", "daemon.start.lock") {
		t.Fatalf("DaemonLockPath=%q", got)
	}
	if got := DaemonLogPath(state); got != filepath.Join(state, "run", "daemon.log") {
		t.Fatalf("DaemonLogPath=%q", got)
	}
	if got := DaemonSupervisedPath(state); got != filepath.Join(state, "run", "daemon.supervised") {
		t.Fatalf("DaemonSupervisedPath=%q", got)
	}
	deep := filepath.Join(state, strings.Repeat("a", 45), strings.Repeat("b", 45), strings.Repeat("c", 20))
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "/tmp/ccmd-first")
	sock := DaemonSocketPath(deep)
	t.Setenv("TMPDIR", "/tmp/ccmd-second")
	if got := DaemonSocketPath(deep); got != sock {
		t.Fatalf("DaemonSocketPath changed across TMPDIR values: %q, %q", sock, got)
	}
	if len(sock) > maxUnixSockPathLen || filepath.Dir(sock) != "/tmp" || !strings.HasPrefix(filepath.Base(sock), fmt.Sprintf("ccmd-%d-", os.Geteuid())) {
		t.Fatalf("deep DaemonSocketPath=%q (len %d)", sock, len(sock))
	}
	// A nonexistent leaf under a symlinked parent must produce the exact same
	// socket path before and after MkdirAll (macOS /var -> /private/var).
	link := filepath.Join(state, "link")
	if err := os.Symlink(deep, link); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(link, ".config", "ccmorph")
	before := DaemonSocketPath(pending)
	if err := os.MkdirAll(pending, 0o700); err != nil {
		t.Fatal(err)
	}
	after := DaemonSocketPath(pending)
	if before != after {
		t.Fatalf("DaemonSocketPath drifted across MkdirAll: before=%q after=%q", before, after)
	}
}

func TestDaemonLeaseLifecycleMethods(t *testing.T) {
	var nilLease *DaemonLease
	if nilLease.Dead() {
		t.Fatal("nil lease must not report Dead")
	}
	if nilLease.Lost() != nil {
		t.Fatal("nil lease Lost must be nil")
	}
	nilLease.Close() // must not panic

	lost := make(chan struct{})
	closed := 0
	l := NewDaemonLease(os.Getpid(), "41234", lost, func() { closed++ })
	if !l.Daemon || l.PID != os.Getpid() || l.Port != "41234" {
		t.Fatalf("unexpected lease: %+v", l)
	}
	if l.Lost() != lost {
		t.Fatal("Lost channel mismatch")
	}
	if l.Dead() {
		t.Fatal("open lost channel must not be Dead")
	}
	close(lost)
	if !l.Dead() {
		t.Fatal("closed lost channel must be Dead")
	}
	l.Close()
	l.Close()
	if closed != 1 {
		t.Fatalf("closeFn called %d times, want 1", closed)
	}

	// Fallback PID probe when lost channel is nil.
	live := &DaemonLease{PID: os.Getpid()}
	if live.Dead() {
		t.Fatal("self PID must not be Dead")
	}
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	dead := &DaemonLease{PID: child.Process.Pid}
	if !dead.Dead() {
		t.Fatal("exited child PID must be Dead")
	}
}

func TestDaemonControlRPCs(t *testing.T) {
	state := t.TempDir()
	var evicted string
	var drained atomic.Bool
	var mu sync.Mutex

	stop := startFakeDaemon(t, state, fakeDaemonOpts{
		sessions: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(SessionsResponse{Sessions: map[string]string{"4242": "work"}})
		},
		evict: func(w http.ResponseWriter, r *http.Request) {
			var req EvictRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			evicted = req.Profile
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
		},
		drain: func(w http.ResponseWriter, r *http.Request) {
			drained.Store(true)
			_, _ = w.Write([]byte(`{"ok":true}`))
		},
	})
	defer stop()

	if got := DaemonSessionProfile(state, 4242); got != "work" {
		t.Fatalf("DaemonSessionProfile(4242)=%q, want work", got)
	}
	if got := DaemonSessionProfile(state, 9999); got != "" {
		t.Fatalf("DaemonSessionProfile(9999)=%q, want empty", got)
	}
	if got := DaemonSessionProfile("", 4242); got != "" {
		t.Fatalf("DaemonSessionProfile('')=%q, want empty", got)
	}
	if got := DaemonSessionProfile(state, 0); got != "" {
		t.Fatalf("DaemonSessionProfile(0)=%q, want empty", got)
	}
	if got := DaemonSessions(""); got != nil {
		t.Fatalf("DaemonSessions('')=%v, want nil", got)
	}

	EvictDaemonProfile("", "work")
	EvictDaemonProfile(state, "")
	EvictDaemonProfile(state, "work")
	mu.Lock()
	gotEvicted := evicted
	mu.Unlock()
	if gotEvicted != "work" {
		t.Fatalf("evicted=%q, want work", gotEvicted)
	}

	if err := SendDaemonDrain(DaemonSocketPath(state)); err != nil {
		t.Fatalf("SendDaemonDrain: %v", err)
	}
	if !drained.Load() {
		t.Fatal("drain handler was not called")
	}

	// Non-200 / bad JSON / unreachable error paths.
	badState := t.TempDir()
	stopBad := startFakeDaemon(t, badState, fakeDaemonOpts{
		health: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		},
		sessions: func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		},
	})
	if _, err := ProbeDaemonHealth(DaemonSocketPath(badState)); err == nil {
		t.Fatal("expected error on 500 /health")
	}
	if got := DaemonSessions(badState); got != nil {
		t.Fatalf("500 /sessions=%v, want nil", got)
	}
	stopBad()

	badJSONState := t.TempDir()
	stopBadJSON := startFakeDaemon(t, badJSONState, fakeDaemonOpts{
		sessions: func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not-json"))
		},
	})
	if got := DaemonSessions(badJSONState); got != nil {
		t.Fatalf("invalid json /sessions=%v, want nil", got)
	}
	stopBadJSON()

	missing := filepath.Join(t.TempDir(), "missing")
	if got := DaemonSessions(missing); got != nil {
		t.Fatalf("unreachable DaemonSessions=%v, want nil", got)
	}
	EvictDaemonProfile(missing, "work")
	if err := SendDaemonDrain(DaemonSocketPath(missing)); err == nil {
		t.Fatal("expected error draining missing socket")
	}
}

func TestDaemonAcquireLeaseNativeAndFailureCases(t *testing.T) {
	t.Run("native_lease_closes_cleanly", func(t *testing.T) {
		state := t.TempDir()
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_ = json.NewEncoder(w).Encode(LeaseResponse{OK: true, PID: 1234, Native: true})
		})
		defer stop()

		lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 10, nil)
		if !ok || !lease.Native || lease.PID != 1234 {
			t.Fatalf("native lease=(%+v, %v)", lease, ok)
		}
		lease.Close() // safe no-op
	})

	t.Run("refused_lease_with_error", func(t *testing.T) {
		state := t.TempDir()
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_ = json.NewEncoder(w).Encode(LeaseResponse{OK: false, Refused: true, Error: "model unsupported"})
		})
		defer stop()

		var errBuf bytes.Buffer
		lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 11, &errBuf)
		if ok || !lease.Refused || !strings.Contains(errBuf.String(), "ccmorph: model unsupported") {
			t.Fatalf("refused=(%+v, %v) err=%q", lease, ok, errBuf.String())
		}
	})

	t.Run("not_ok_without_error_message", func(t *testing.T) {
		state := t.TempDir()
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_ = json.NewEncoder(w).Encode(LeaseResponse{OK: false})
		})
		defer stop()

		var errBuf bytes.Buffer
		lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 12, &errBuf)
		if ok || lease.Refused || !strings.Contains(errBuf.String(), "adapter did not start.") {
			t.Fatalf("not-ok=(%+v, %v) err=%q", lease, ok, errBuf.String())
		}
	})

	t.Run("invalid_json_response", func(t *testing.T) {
		state := t.TempDir()
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("not-json\n"))
		})
		defer stop()

		var errBuf bytes.Buffer
		_, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 13, &errBuf)
		if ok || !strings.Contains(errBuf.String(), "invalid daemon response") {
			t.Fatalf("invalid json ok=%v err=%q", ok, errBuf.String())
		}
	})

	t.Run("ndjson_draining_retries_then_succeeds", func(t *testing.T) {
		state := t.TempDir()
		var n atomic.Int32
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(LeaseResponse{OK: false, Draining: true})
				return
			}
			_ = json.NewEncoder(w).Encode(LeaseResponse{OK: true, PID: os.Getpid(), Port: "45678"})
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		})
		defer stop()

		lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 14, nil)
		if !ok || lease.Port != "45678" {
			t.Fatalf("ndjson draining retry=(%+v, %v)", lease, ok)
		}
		lease.Close()
	})

	t.Run("eof_before_newline_retries", func(t *testing.T) {
		state := t.TempDir()
		var n atomic.Int32
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				return
			}
			_ = json.NewEncoder(w).Encode(LeaseResponse{OK: true, PID: os.Getpid(), Port: "45679"})
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
		})
		defer stop()

		lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 15, nil)
		if !ok || lease.Port != "45679" {
			t.Fatalf("eof retry=(%+v, %v)", lease, ok)
		}
		lease.Close()
	})
}

type leaseProgressWriter struct {
	bytes.Buffer
	waiting chan struct{}
}

func (w *leaseProgressWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("(5s)")) {
		close(w.waiting)
	}
	return w.Buffer.Write(p)
}

func TestDaemonAcquireLeaseSlowStartProgress(t *testing.T) {
	saved := leaseProgressTick
	leaseProgressTick = 12 * time.Millisecond
	t.Cleanup(func() { leaseProgressTick = saved })

	progress := leaseProgressWriter{waiting: make(chan struct{})}
	state := t.TempDir()
	stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-progress.waiting:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(LeaseResponse{OK: true, PID: os.Getpid(), Port: "46789"})
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	})
	defer stop()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lease, ok := AcquireDaemonLeaseContext(ctx, "", "", state, filepath.Join(state, "profiles"), "gw", "claude-sonnet-5-5[1m]", "session", 16, &progress)
	if !ok {
		t.Fatalf("slow-start AcquireDaemonLease failed: %q", progress.String())
	}
	lease.Close()

	got := progress.String()
	if !strings.Contains(got, "ccmorph: Starting adapter for 'gw (claude-sonnet-5-5)'…\n") {
		t.Fatalf("missing 1s starting progress line (with bare model): %q", got)
	}
	if !strings.Contains(got, "ccmorph: Waiting for 'gw' adapter (5s); Ctrl-C to cancel.\n") {
		t.Fatalf("missing 5s waiting progress line: %q", got)
	}
}

func TestEnsureDaemonRunningSupervisedRestartAndStaleDrain(t *testing.T) {
	t.Run("waits_for_supervised_restart", func(t *testing.T) {
		saved := supervisedRestartGrace
		supervisedRestartGrace = 800 * time.Millisecond
		t.Cleanup(func() { supervisedRestartGrace = saved })

		state := t.TempDir()
		if err := os.MkdirAll(paths.RunDir(state), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(DaemonSupervisedPath(state), []byte("99999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stop func()
		started := make(chan struct{})
		go func() {
			time.Sleep(80 * time.Millisecond)
			stop = startFakeDaemon(t, state, fakeDaemonOpts{})
			close(started)
		}()
		t.Cleanup(func() {
			<-started
			if stop != nil {
				stop()
			}
		})

		sock, err := ensureDaemonRunning(context.Background(), "/nonexistent/core", state, filepath.Join(state, "profiles"), desiredCoreIdentity("/nonexistent/core", ""), AmbientProxyFingerprint())
		if err != nil || sock != DaemonSocketPath(state) {
			t.Fatalf("ensureDaemonRunning during supervised restart = (%q, %v)", sock, err)
		}
	})

	t.Run("drains_stale_auto_daemon_under_lock", func(t *testing.T) {
		state := t.TempDir()
		var drained atomic.Bool
		sockPath := DaemonSocketPath(state)
		stop := startFakeDaemon(t, state, fakeDaemonOpts{
			health: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(DaemonHealth{
					PID:        os.Getpid(),
					Binary:     "0.0.1|0|stale",
					ProxyEnv:   "stale",
					Supervised: false,
				})
			},
			drain: func(w http.ResponseWriter, r *http.Request) {
				drained.Store(true)
				_ = os.Remove(sockPath)
				_, _ = w.Write([]byte(`{"ok":true}`))
			},
		})
		defer stop()

		script := filepath.Join(t.TempDir(), "exit-core")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureDaemonRunning(context.Background(), script, state, filepath.Join(state, "profiles"), desiredCoreIdentity(script, ""), AmbientProxyFingerprint()); err == nil {
			t.Fatal("expected ensureDaemonRunning to fail after draining stale daemon and spawning exit-1 script")
		}
		if !drained.Load() {
			t.Fatal("expected stale unsupervised daemon to be drained")
		}
	})

	t.Run("acquire_fails_when_ensure_daemon_fails", func(t *testing.T) {
		state := t.TempDir()
		var errBuf bytes.Buffer
		_, ok := AcquireDaemonLeaseContext(context.Background(), filepath.Join(t.TempDir(), "missing-core"), "", state, filepath.Join(state, "profiles"), "gw", "", "session", 17, &errBuf)
		if ok || !strings.Contains(errBuf.String(), "ccmorph: 'gw':") {
			t.Fatalf("expected AcquireDaemonLease failure message, got ok=%v err=%q", ok, errBuf.String())
		}
	})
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
	lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 9001, &errBuf)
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
	lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, profiles, "gw", "m1", "session", 9002, &errBuf)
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
	for _, tc := range []struct {
		name, diagnostic string
		directory        bool
	}{
		{"regular-log", "(see ", false},
		{"directory-log", "(could not open log ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			profiles := filepath.Join(state, "profiles")
			if err := os.MkdirAll(profiles, 0o700); err != nil {
				t.Fatal(err)
			}

			logPath := DaemonLogPath(state)
			if tc.directory {
				if err := os.MkdirAll(logPath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			outFile := filepath.Join(t.TempDir(), "lockfd.out")
			script := filepath.Join(t.TempDir(), "fake-core")
			body := "#!/bin/sh\nset -e\nprintf out\nprintf err >&2\n" +
				"fd=\"$" + DaemonLockFDEnv + "\"\n" +
				"open=no\n" +
				"if [ -n \"$fd\" ] && [ -e \"/dev/fd/$fd\" ]; then open=yes; fi\n" +
				"printf '%s:%s' \"$fd\" \"$open\" > '" + outFile + "'\n" +
				"exit 1\n"
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}

			_, err := ensureDaemonRunning(context.Background(), script, state, profiles, desiredCoreIdentity(script, ""), AmbientProxyFingerprint())
			if err == nil || !strings.Contains(err.Error(), "daemon exited before readiness "+tc.diagnostic+logPath) {
				t.Fatalf("startup error = %v; want child exit with %s%s", err, tc.diagnostic, logPath)
			}
			raw, readErr := os.ReadFile(outFile)
			if readErr != nil {
				t.Fatalf("fake-core did not write output: %v (ensureDaemonRunning err=%v)", readErr, err)
			}
			if got := strings.TrimSpace(string(raw)); got != "3:yes" {
				t.Fatalf("child observed %q, want 3:yes", got)
			}
		})
	}
}

func TestStartupLockBoundsDeadlineFreeWait(t *testing.T) {
	t.Setenv("CCMORPH_ADAPTER_START_TIMEOUT", "0.05")
	state := t.TempDir()
	_, unlock, err := LockStartup(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unlock() }()
	done := make(chan error, 1)
	go func() {
		_, release, err := LockStartup(state)
		if release != nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), DaemonLockPath(state)) {
			t.Fatalf("startup lock error = %v; want timeout naming %s", err, DaemonLockPath(state))
		}
	case <-time.After(paths.LockWait):
		unlock()
		unlock = func() {}
		<-done
		t.Fatal("startup lock ignored CCMORPH_ADAPTER_START_TIMEOUT")
	}
}

func TestAcquireDaemonLeaseContextCancelsPromptly(t *testing.T) {
	t.Run("blocked_lease_headers", func(t *testing.T) {
		state := t.TempDir()
		entered := make(chan struct{})
		release := make(chan struct{})
		stop := startFakeDaemonUnixServer(t, state, func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		})
		defer func() {
			close(release)
			stop()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() {
			_, ok := AcquireDaemonLeaseContext(ctx, "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 21, nil)
			done <- ok
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("AcquireDaemonLeaseContext did not reach /lease handler")
		}
		cancel()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("canceled AcquireDaemonLeaseContext unexpectedly succeeded")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("AcquireDaemonLeaseContext did not abort promptly on context cancel")
		}
	})

	t.Run("blocked_startup_flock", func(t *testing.T) {
		state := t.TempDir()
		_, unlock, err := LockStartup(state)
		if err != nil {
			t.Fatalf("LockStartup: %v", err)
		}
		defer unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, ok := AcquireDaemonLeaseContext(ctx, "/nonexistent/core", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 22, nil)
		if ok {
			t.Fatal("canceled AcquireDaemonLeaseContext under held startup lock unexpectedly succeeded")
		}
		if elapsed := time.Since(start); elapsed > 1*time.Second {
			t.Fatalf("AcquireDaemonLeaseContext took %v under held startup lock, want < 1s", elapsed)
		}
	})

	t.Run("blocked_drain", func(t *testing.T) {
		state := t.TempDir()
		inDrain := make(chan struct{})
		releaseDrain := make(chan struct{})
		stop := startFakeDaemon(t, state, fakeDaemonOpts{
			health: func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(DaemonHealth{
					PID:        os.Getpid(),
					Binary:     "stale",
					ProxyEnv:   "stale",
					Supervised: false,
				})
			},
			drain: func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-inDrain:
				default:
					close(inDrain)
				}
				select {
				case <-releaseDrain:
				case <-r.Context().Done():
				}
			},
		})
		defer func() {
			close(releaseDrain)
			stop()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool, 1)
		go func() {
			_, ok := AcquireDaemonLeaseContext(ctx, "/nonexistent/core", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 23, nil)
			done <- ok
		}()
		select {
		case <-inDrain:
		case <-time.After(3 * time.Second):
			t.Fatal("AcquireDaemonLeaseContext did not reach stalled /drain handler")
		}
		start := time.Now()
		cancel()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("canceled AcquireDaemonLeaseContext during stalled drain unexpectedly succeeded")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("AcquireDaemonLeaseContext did not abort promptly on stalled /drain")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("stalled /drain cancellation took %v, want < 500ms", elapsed)
		}
	})
}
