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
	"sync/atomic"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

func eq[T comparable](t *testing.T, got, want T, what string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// ndjson encodes once, raw writes bytes verbatim, streamLease encodes and
// holds the stream open until the client goes away, and retryAfter switches to
// then after the first n counted hits.
func ndjson(v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(v)
	}
}

func raw(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) }
}

func streamLease(v LeaseResponse) http.HandlerFunc {
	write := ndjson(v)
	return func(w http.ResponseWriter, r *http.Request) {
		write(w, r)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}
}

func retryAfter(n int32, until, then http.HandlerFunc) func(*atomic.Int32) http.HandlerFunc {
	return func(hits *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) <= n {
				until(w, r)
			} else {
				then(w, r)
			}
		}
	}
}

func fail500(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }

func drain503(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(DrainingHeader, "1")
	fail500(w, nil)
	_, _ = w.Write([]byte(`{"error":"daemon draining","draining":true}` + "\n"))
}

type fakeDaemonOpts struct{ health, lease, sessions, evict, drain http.HandlerFunc }

// startFakeDaemon serves the daemon control surface on the state dir's socket.
func startFakeDaemon(t *testing.T, state string, opts fakeDaemonOpts) func() {
	t.Helper()
	sockPath := DaemonSocketPath(state)
	noErr(t, os.MkdirAll(filepath.Dir(sockPath), 0o700))
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	noErr(t, err)
	if opts.health == nil {
		opts.health = ndjson(DaemonHealth{PID: os.Getpid(), Binary: bridge.CurrentCoreIdentity(""), ProxyEnv: AmbientProxyFingerprint(), Supervised: true})
	}
	mux := http.NewServeMux()
	for _, h := range []struct {
		route string
		fn    http.HandlerFunc
	}{{RouteHealth, opts.health}, {RouteLease, opts.lease}, {RouteSessions, opts.sessions}, {RouteEvict, opts.evict}, {RouteDrain, opts.drain}} {
		if h.fn != nil {
			mux.HandleFunc(h.route, h.fn)
		}
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return func() { _ = srv.Close(); _ = ln.Close(); _ = os.Remove(sockPath) }
}

func TestDaemonPathsAndLongSocketFallback(t *testing.T) {
	state := t.TempDir()
	eq(t, DaemonRecordPath(state), filepath.Join(state, "run", "daemon.json"), "DaemonRecordPath")
	eq(t, DaemonLockPath(state), filepath.Join(state, "run", "daemon.start.lock"), "DaemonLockPath")
	eq(t, DaemonLogPath(state), filepath.Join(state, "run", "daemon.log"), "DaemonLogPath")
	eq(t, DaemonSupervisedPath(state), filepath.Join(state, "run", "daemon.supervised"), "DaemonSupervisedPath")
	deep := filepath.Join(state, strings.Repeat("a", 45), strings.Repeat("b", 45), strings.Repeat("c", 20))
	noErr(t, os.MkdirAll(deep, 0o700))
	// Audit #59: the long-path fallback is TMPDIR-independent and owner-scoped.
	t.Setenv("TMPDIR", "/tmp/ccmd-first")
	sock := DaemonSocketPath(deep)
	t.Setenv("TMPDIR", "/tmp/ccmd-second")
	eq(t, DaemonSocketPath(deep), sock, "DaemonSocketPath across TMPDIR values")
	prefix := fmt.Sprintf("ccmd-%d-", os.Geteuid())
	eq(t, len(sock) <= maxUnixSockPathLen && filepath.Dir(sock) == "/tmp" && strings.HasPrefix(filepath.Base(sock), prefix), true, fmt.Sprintf("deep fallback socket %q must be %s… under /tmp", sock, prefix))
	// Audit #59: the path is stable before and after MkdirAll under a symlinked
	// parent (macOS /var -> /private/var).
	link := filepath.Join(state, "link")
	noErr(t, os.Symlink(deep, link))
	pending := filepath.Join(link, ".config", "ccmorph")
	before := DaemonSocketPath(pending)
	noErr(t, os.MkdirAll(pending, 0o700))
	eq(t, DaemonSocketPath(pending), before, "DaemonSocketPath across MkdirAll")
}

func TestDaemonLeaseLifecycleMethods(t *testing.T) {
	var nilLease *DaemonLease
	eq(t, nilLease.Dead(), false, "nil lease Dead")
	eq(t, nilLease.Lost() == nil, true, "nil lease Lost")
	nilLease.Close() // must not panic

	lost := make(chan struct{})
	closed := 0
	l := NewDaemonLease(os.Getpid(), "41234", lost, func() { closed++ })
	eq(t, l.Daemon && l.PID == os.Getpid() && l.Port == "41234", true, "lease fields")
	eq(t, l.Lost() == lost, true, "Lost channel identity")
	eq(t, l.Dead(), false, "open lost channel")
	close(lost)
	eq(t, l.Dead(), true, "closed lost channel")
	l.Close()
	l.Close()
	eq(t, closed, 1, "closeFn calls")

	eq(t, (&DaemonLease{PID: os.Getpid()}).Dead(), false, "self PID probe")
	child := exec.Command("true")
	noErr(t, child.Run())
	eq(t, (&DaemonLease{PID: child.Process.Pid}).Dead(), true, "exited child PID probe")
}

func TestDaemonControlRPCs(t *testing.T) {
	state := t.TempDir()
	var evicted atomic.Pointer[string]
	var drained atomic.Bool
	stop := startFakeDaemon(t, state, fakeDaemonOpts{
		sessions: ndjson(SessionsResponse{Sessions: map[string]string{"4242": "work"}}),
		evict: func(w http.ResponseWriter, r *http.Request) {
			var req EvictRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			evicted.Store(&req.Profile)
			_, _ = w.Write([]byte(`{"ok":true}`))
		},
		drain: func(w http.ResponseWriter, _ *http.Request) {
			drained.Store(true)
			_, _ = w.Write([]byte(`{"ok":true}`))
		},
	})
	defer stop()

	eq(t, DaemonSessionProfile(state, 4242), "work", "DaemonSessionProfile(4242)")
	for _, bad := range []struct {
		state string
		pid   int
	}{{state, 9999}, {"", 4242}, {state, 0}} {
		eq(t, DaemonSessionProfile(bad.state, bad.pid), "", "DaemonSessionProfile guard")
	}
	eq(t, DaemonSessions("") == nil, true, `DaemonSessions("")`)
	EvictDaemonProfile("", "work")
	EvictDaemonProfile(state, "")
	EvictDaemonProfile(state, "work")
	eq(t, *evicted.Load(), "work", "evicted profile")
	eq(t, SendDaemonDrain(DaemonSocketPath(state)), nil, "SendDaemonDrain")
	eq(t, drained.Load(), true, "drain handler called")

	bad := t.TempDir()
	stopBad := startFakeDaemon(t, bad, fakeDaemonOpts{health: fail500, sessions: raw("not-json")})
	defer stopBad()
	_, err := ProbeDaemonHealth(DaemonSocketPath(bad))
	eq(t, err != nil, true, "500 /health error")
	eq(t, DaemonSessions(bad) == nil, true, "invalid json /sessions")

	missing := filepath.Join(t.TempDir(), "missing")
	eq(t, DaemonSessions(missing) == nil, true, "unreachable DaemonSessions")
	EvictDaemonProfile(missing, "work")
	eq(t, SendDaemonDrain(DaemonSocketPath(missing)) != nil, true, "drain missing socket error")
}

func TestDaemonAcquireLeaseResponses(t *testing.T) {
	for _, tc := range []struct {
		name         string
		handler      func(hits *atomic.Int32) http.HandlerFunc
		want         string // ok/pid/native/port/refused
		wantErr      string
		wantAttempts int32
	}{
		{"native_lease_closes_cleanly", retryAfter(0, nil, ndjson(LeaseResponse{OK: true, PID: 1234, Native: true})), "true/1234/true//false", "", 0},
		{"refused_lease_with_error", retryAfter(0, nil, ndjson(LeaseResponse{OK: false, Refused: true, Error: "model unsupported"})), "false/0/false//true", "ccmorph: model unsupported", 0},
		{"not_ok_without_error_message", retryAfter(0, nil, ndjson(LeaseResponse{OK: false})), "false/0/false//false", "adapter did not start.", 0},
		{"invalid_json_response", retryAfter(0, nil, raw("not-json\n")), "false/0/false//false", "invalid daemon response", 0},
		{"ndjson_draining_retries_then_succeeds", retryAfter(1, ndjson(LeaseResponse{OK: false, Draining: true}), streamLease(LeaseResponse{OK: true, Port: "45678"})), "true/0/false/45678/false", "", 0},
		{"eof_before_newline_retries", retryAfter(1, raw(""), streamLease(LeaseResponse{OK: true, Port: "45679"})), "true/0/false/45679/false", "", 0},
		{"retries_on_503_draining", retryAfter(2, drain503, streamLease(LeaseResponse{OK: true, Port: "45555"})), "true/0/false/45555/false", "", 3},
		{"stops_after_bounded_draining_retries", retryAfter(9, drain503, drain503), "false/0/false//false", "daemon draining", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			var hits atomic.Int32
			stop := startFakeDaemon(t, state, fakeDaemonOpts{lease: tc.handler(&hits)})
			defer stop()
			var errBuf bytes.Buffer
			lease, ok := AcquireDaemonLeaseContext(context.Background(), "", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 14, &errBuf)
			eq(t, fmt.Sprintf("%v/%d/%v/%s/%v", ok, lease.PID, lease.Native, lease.Port, lease.Refused), tc.want, "lease outcome")
			eq(t, strings.Contains(errBuf.String(), tc.wantErr), true, "acquire error output")
			if tc.wantAttempts != 0 {
				eq(t, hits.Load(), tc.wantAttempts, "lease attempts")
			}
			if ok {
				lease.Close()
			}
		})
	}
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
	stop := startFakeDaemon(t, state, fakeDaemonOpts{lease: func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-progress.waiting:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(LeaseResponse{OK: true, PID: os.Getpid(), Port: "46789"})
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}})
	defer stop()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lease, ok := AcquireDaemonLeaseContext(ctx, "", "", state, filepath.Join(state, "profiles"), "gw", "claude-sonnet-5-5[1m]", "session", 16, &progress)
	eq(t, ok, true, fmt.Sprintf("slow-start acquire (progress=%q)", progress.String()))
	lease.Close()
	eq(t, strings.Contains(progress.String(), "ccmorph: Starting adapter for 'gw (claude-sonnet-5-5)'…\n"), true, "1s starting progress line (bare model)")
	eq(t, strings.Contains(progress.String(), "ccmorph: Waiting for 'gw' adapter (5s); Ctrl-C to cancel.\n"), true, "5s waiting progress line")
}

func TestEnsureDaemonRunningSupervisedRestartAndStaleDrain(t *testing.T) {
	t.Run("waits_for_supervised_restart", func(t *testing.T) {
		saved := supervisedRestartGrace
		supervisedRestartGrace = 800 * time.Millisecond
		t.Cleanup(func() { supervisedRestartGrace = saved })

		state := t.TempDir()
		noErr(t, os.MkdirAll(paths.RunDir(state), 0o700))
		noErr(t, os.WriteFile(DaemonSupervisedPath(state), []byte("99999\n"), 0o600))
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
		eq(t, err, nil, "ensureDaemonRunning during supervised restart")
		eq(t, sock, DaemonSocketPath(state), "socket path after supervised restart")
	})

	t.Run("drains_stale_auto_daemon_under_lock", func(t *testing.T) {
		state := t.TempDir()
		var drained atomic.Bool
		sockPath := DaemonSocketPath(state)
		stop := startFakeDaemon(t, state, fakeDaemonOpts{
			health: ndjson(DaemonHealth{PID: os.Getpid(), Binary: "0.0.1|0|stale", ProxyEnv: "stale"}),
			drain: func(w http.ResponseWriter, _ *http.Request) {
				drained.Store(true)
				_ = os.Remove(sockPath)
				_, _ = w.Write([]byte(`{"ok":true}`))
			},
		})
		defer stop()

		script := filepath.Join(t.TempDir(), "exit-core")
		noErr(t, os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o700))
		_, err := ensureDaemonRunning(context.Background(), script, state, filepath.Join(state, "profiles"), desiredCoreIdentity(script, ""), AmbientProxyFingerprint())
		eq(t, err != nil, true, "failure after draining stale daemon and spawning exit-1 script")
		eq(t, drained.Load(), true, "stale daemon drained")
	})

	t.Run("acquire_fails_when_ensure_daemon_fails", func(t *testing.T) {
		state := t.TempDir()
		var errBuf bytes.Buffer
		_, ok := AcquireDaemonLeaseContext(context.Background(), filepath.Join(t.TempDir(), "missing-core"), "", state, filepath.Join(state, "profiles"), "gw", "", "session", 17, &errBuf)
		eq(t, ok, false, "acquire with missing core")
		eq(t, strings.Contains(errBuf.String(), "ccmorph: 'gw':"), true, "AcquireDaemonLease failure message")
	})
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
			logPath := DaemonLogPath(state)
			if tc.directory {
				noErr(t, os.MkdirAll(logPath, 0o700))
			}
			outFile := filepath.Join(t.TempDir(), "lockfd.out")
			script := filepath.Join(t.TempDir(), "fake-core")
			body := "#!/bin/sh\nset -e\nprintf out\nprintf err >&2\n" +
				"fd=\"$" + DaemonLockFDEnv + "\"\n" +
				"open=no\n" +
				"if [ -n \"$fd\" ] && [ -e \"/dev/fd/$fd\" ]; then open=yes; fi\n" +
				"printf '%s:%s' \"$fd\" \"$open\" > '" + outFile + "'\n" +
				"exit 1\n"
			noErr(t, os.WriteFile(script, []byte(body), 0o700))

			_, err := ensureDaemonRunning(context.Background(), script, state, filepath.Join(state, "profiles"), desiredCoreIdentity(script, ""), AmbientProxyFingerprint())
			eq(t, strings.Contains(fmt.Sprint(err), "daemon exited before readiness "+tc.diagnostic+logPath), true, fmt.Sprintf("startup error %v", err))
			raw, readErr := os.ReadFile(outFile)
			noErr(t, readErr)
			eq(t, strings.TrimSpace(string(raw)), "3:yes", "child lock FD")
		})
	}
}

func TestStartupLockBoundsDeadlineFreeWait(t *testing.T) {
	t.Setenv("CCMORPH_ADAPTER_START_TIMEOUT", "0.05")
	state := t.TempDir()
	_, unlock, err := LockStartup(state)
	noErr(t, err)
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
		eq(t, errors.Is(err, context.DeadlineExceeded) && strings.Contains(err.Error(), DaemonLockPath(state)), true, fmt.Sprintf("startup lock error %v", err))
	case <-time.After(paths.LockWait):
		unlock()
		unlock = func() {}
		<-done
		t.Fatal("startup lock ignored CCMORPH_ADAPTER_START_TIMEOUT")
	}
}

func TestAcquireDaemonLeaseContextCancelsPromptly(t *testing.T) {
	stall := func(entered, release chan struct{}) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-entered:
			default:
				close(entered)
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}
	for _, tc := range []struct {
		name    string
		core    string
		wantMax time.Duration
		opts    func(entered, release chan struct{}) fakeDaemonOpts
	}{
		{"lease_headers", "", time.Second, func(e, rel chan struct{}) fakeDaemonOpts { return fakeDaemonOpts{lease: stall(e, rel)} }},
		{"stalled_drain", "/nonexistent/core", 500 * time.Millisecond, func(e, rel chan struct{}) fakeDaemonOpts {
			return fakeDaemonOpts{health: ndjson(DaemonHealth{PID: os.Getpid(), Binary: "stale", ProxyEnv: "stale"}), drain: stall(e, rel)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			entered, release := make(chan struct{}), make(chan struct{})
			stop := startFakeDaemon(t, state, tc.opts(entered, release))
			defer func() { close(release); stop() }()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan bool, 1)
			go func() {
				_, ok := AcquireDaemonLeaseContext(ctx, tc.core, "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 21, nil)
				done <- ok
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("acquire never reached the stalled handler")
			}
			start := time.Now()
			cancel()
			select {
			case ok := <-done:
				eq(t, ok, false, "canceled acquire")
			case <-time.After(1 * time.Second):
				t.Fatal("acquire did not abort promptly on cancel")
			}
			eq(t, time.Since(start) < tc.wantMax, true, "cancellation promptness")
		})
	}

	t.Run("held_startup_flock", func(t *testing.T) {
		state := t.TempDir()
		_, unlock, err := LockStartup(state)
		noErr(t, err)
		defer unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, ok := AcquireDaemonLeaseContext(ctx, "/nonexistent/core", "", state, filepath.Join(state, "profiles"), "gw", "m1", "session", 22, nil)
		eq(t, ok, false, "acquire under held startup lock")
		eq(t, time.Since(start) < time.Second, true, "flock-wait cancellation promptness")
	})
}
