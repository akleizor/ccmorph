package util

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// requireUnixSocket skips a test whose subject must bind a private Unix socket,
// but only on the sandbox's permission refusal (same policy as requireLoopback
// for #611): EPERM or EACCES at bind is a stable environment fact and gets one
// loud skip; every other listen error stays a visible failure.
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

// stubDaemon is a stand-in for a live daemon on daemon.sock: it answers /health
// with a fixed identity and, on /drain, unlinks its socket the way the real
// daemon's Drain does. Nothing else is served — these tests judge the client.
type stubDaemon struct {
	sockPath string
	ln       net.Listener
	srv      *http.Server

	mu       sync.Mutex
	identity string
	proxy    string

	drained           atomic.Bool
	supervisedReports bool
}

func tryStartStubDaemon(sockPath, identity, proxy string, supervised bool) (*stubDaemon, error) {
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, err
	}
	s := &stubDaemon{sockPath: sockPath, ln: ln, identity: identity, proxy: proxy, supervisedReports: supervised}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		h := DaemonHealth{
			PID:        os.Getpid(),
			Binary:     s.identity,
			ProxyEnv:   s.proxy,
			Version:    currentCoreVersion(),
			Supervised: s.supervisedReports,
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(h)
	})
	mux.HandleFunc("/drain", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		_, _ = w.Write([]byte("{\"ok\":true}\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		if s.drained.CompareAndSwap(false, true) {
			go func() {
				_ = s.ln.Close()
				_ = os.Remove(s.sockPath)
				_ = s.srv.Close()
			}()
		}
	})
	s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

func startStubDaemon(t *testing.T, sockPath, identity, proxy string, supervised bool) *stubDaemon {
	t.Helper()
	s, err := tryStartStubDaemon(sockPath, identity, proxy, supervised)
	if err != nil {
		t.Fatalf("stub bind %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = s.srv.Close() })
	return s
}

// fileIdentity fingerprints a scratch file as a core binary identity whose
// mtime (and therefore its order against other identities) the test controls.
func fileIdentity(t *testing.T, name string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	syscall.ForkLock.Lock()
	err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-age)
	if err := os.Chtimes(p, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	return BinaryIdentity(p)
}

// spawnerCore is a core whose auto-spawn as an unsupervised daemon leaves a
// marker behind; it exits at once, so a spawn also fails readiness.
func spawnerCore(t *testing.T) (path, marker, identity string) {
	t.Helper()
	dir := t.TempDir()
	path = filepath.Join(dir, "ccmorph-core")
	marker = filepath.Join(dir, "spawned.marker")
	syscall.ForkLock.Lock()
	err := os.WriteFile(path, []byte("#!/bin/sh\necho spawned >>"+strconv.Quote(marker)+"\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return path, marker, BinaryIdentity(path)
}

// GH-2208: a newer client meeting a stale supervised daemon must drain it,
// wait for the supervisor's respawn, and reuse the respawned daemon — never
// spawn a competing unsupervised one.
func TestEnsureDaemonRunningNewerClientRotatesSupervisedDaemon(t *testing.T) {
	requireUnixSocket(t)
	for _, legacy := range []bool{false, true} {
		name := "older binary"
		if legacy {
			name = "legacy empty identity"
		}
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			profiles := filepath.Join(state, "profiles")
			if err := os.MkdirAll(profiles, 0o700); err != nil {
				t.Fatal(err)
			}
			sock := DaemonSocketPath(state)
			if err := os.MkdirAll(DaemonRunDir(state), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(DaemonSupervisedPath(state), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			corePath, spawnMarker, wantID := spawnerCore(t)
			staleID := ""
			if !legacy {
				staleID = fileIdentity(t, "old-core", time.Hour)
			}
			stub := startStubDaemon(t, sock, staleID, AmbientProxyFingerprint(), true)

			// The supervisor's role: once the drain unlinks the socket, bring a
			// supervised daemon with the client's identity back on it.
			respawned := make(chan *stubDaemon, 1)
			go func() {
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(sock); os.IsNotExist(err) {
						if fresh, err := tryStartStubDaemon(sock, wantID, AmbientProxyFingerprint(), true); err == nil {
							respawned <- fresh
							return
						}
					}
					time.Sleep(5 * time.Millisecond)
				}
				respawned <- nil
			}()

			got, err := EnsureDaemonRunning(corePath, state, profiles)
			if err != nil {
				t.Fatalf("EnsureDaemonRunning: %v (stale drained=%v)", err, stub.drained.Load())
			}
			if got != sock {
				t.Fatalf("sockPath = %q, want %q", got, sock)
			}
			if !stub.drained.Load() {
				t.Fatal("newer client did not drain the stale supervised daemon")
			}
			if _, err := os.Stat(spawnMarker); err == nil {
				t.Fatal("newer client spawned a competing unsupervised daemon")
			}
			select {
			case fresh := <-respawned:
				if fresh == nil {
					t.Fatal("respawn never happened")
				}
				t.Cleanup(func() { _ = fresh.srv.Close() })
			case <-time.After(3 * time.Second):
				t.Fatal("respawn never happened")
			}
			if !paths.Exists(DaemonSupervisedPath(state)) {
				t.Fatal("reuse happened without the supervised marker in place")
			}
		})
	}
}

// When no supervisor brings a replacement back within the grace window, the
// client must still fall through to auto-spawn exactly as before.
func TestEnsureDaemonRunningSupervisedNoRespawnStillSpawns(t *testing.T) {
	requireUnixSocket(t)
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := DaemonSocketPath(state)
	if err := os.MkdirAll(DaemonRunDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(DaemonSupervisedPath(state), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := supervisedRestartGrace
	supervisedRestartGrace = 300 * time.Millisecond
	t.Cleanup(func() { supervisedRestartGrace = old })

	startStubDaemon(t, sock, fileIdentity(t, "old-core", time.Hour), AmbientProxyFingerprint(), true)
	corePath, spawnMarker, _ := spawnerCore(t)

	if _, err := EnsureDaemonRunning(corePath, state, profiles); err == nil {
		t.Fatal("expected the fake core spawn to fail readiness, got success")
	}
	if _, err := os.Stat(spawnMarker); err != nil {
		t.Fatalf("no respawn came, yet the fallback auto-spawn was skipped too: %v", err)
	}
}

// GH-2208: a matching or older client reuses the supervised daemon untouched —
// no drain, no downgrade, no spawn.
func TestEnsureDaemonRunningReusesSupervisedWithoutDrain(t *testing.T) {
	requireUnixSocket(t)
	t.Run("matching binary stale proxy", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		sock := DaemonSocketPath(state)
		corePath, spawnMarker, wantID := spawnerCore(t)
		stub := startStubDaemon(t, sock, wantID, "stale-proxy-fingerprint", true)

		got, err := EnsureDaemonRunning(corePath, state, profiles)
		if err != nil || got != sock {
			t.Fatalf("EnsureDaemonRunning = (%q, %v), want reuse", got, err)
		}
		if stub.drained.Load() {
			t.Fatal("matching client drained the supervised daemon")
		}
		if _, err := os.Stat(spawnMarker); err == nil {
			t.Fatal("matching client spawned a second daemon")
		}
	})
	t.Run("older client newer daemon", func(t *testing.T) {
		state := t.TempDir()
		profiles := filepath.Join(state, "profiles")
		if err := os.MkdirAll(profiles, 0o700); err != nil {
			t.Fatal(err)
		}
		sock := DaemonSocketPath(state)
		corePath, spawnMarker, _ := spawnerCore(t)
		olderID := fileIdentity(t, "old-core", time.Hour)
		newerID := fileIdentity(t, "new-core", 0)
		if !IsCoreIdentityOlder(olderID, newerID) {
			t.Fatal("fixture broken: client identity is not older than the daemon's")
		}
		// The client runs the older binary; the supervised daemon is newer.
		if err := os.Chtimes(corePath, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		stub := startStubDaemon(t, sock, newerID, AmbientProxyFingerprint(), true)

		got, err := EnsureDaemonRunning(corePath, state, profiles)
		if err != nil || got != sock {
			t.Fatalf("older client: EnsureDaemonRunning = (%q, %v), want reuse of the newer daemon", got, err)
		}
		if stub.drained.Load() {
			t.Fatal("older client drained the newer supervised daemon")
		}
		if _, err := os.Stat(spawnMarker); err == nil {
			t.Fatal("older client spawned a downgrading daemon")
		}
	})
}
