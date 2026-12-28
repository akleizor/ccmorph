// Package daemonclient owns the Unix-socket client, health/lease wire types,
// and auto-spawn/lease lifecycle for the single ccmorph daemon.
package daemonclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
	"github.com/akleizor/ccmorph/util/wire"
)

const (
	daemonStartTimeout = 15 * time.Second
	maxUnixSockPathLen = 95 // macOS sun_path is 104 bytes incl. NUL

	// DaemonLockFDEnv carries the inherited DaemonLockPath file descriptor from
	// EnsureDaemonRunning to an auto-spawned daemon child so StartControl does
	// not deadlock re-acquiring the parent's flock.
	DaemonLockFDEnv = "CCMORPH_DAEMON_LOCK_FD"
)

// supervisedRestartGrace is how long EnsureDaemonRunning polls for a supervised
// `ccmorph serve` replacement to rebind daemon.sock after an expected restart
// before falling back to auto-spawning an unsupervised daemon.
var supervisedRestartGrace = 2500 * time.Millisecond

// DaemonHealth is the /health payload returned by the single ccmorph daemon.
// Binary is the daemon's captured core identity; Outdated is true when the
// on-disk binary at the daemon's path is strictly newer than that identity,
// i.e. the daemon survived an upgrade without being restarted (GH-2209).
type DaemonHealth struct {
	PID        int      `json:"pid"`
	Binary     string   `json:"binary"`
	Outdated   bool     `json:"outdated"`
	ProxyEnv   string   `json:"proxy_env,omitempty"`
	Version    string   `json:"version"`
	Supervised bool     `json:"supervised"`
	Draining   bool     `json:"draining"`
	Leases     int      `json:"leases"`
	Profiles   []string `json:"profiles"`
}

// DaemonRecord is the on-disk descriptor of the daemon owning daemon.sock.
type DaemonRecord struct {
	PID        int    `json:"pid"`
	Socket     string `json:"socket"`
	Binary     string `json:"binary"`
	Version    string `json:"version"`
	Supervised bool   `json:"supervised"`
}

// LeaseRequest is the POST /lease request body.
type LeaseRequest struct {
	Profile     string `json:"profile"`
	Model       string `json:"model,omitempty"`
	Role        string `json:"role,omitempty"` // "session" | "subagent"
	LauncherPID int    `json:"launcher_pid,omitempty"`
}

// LeaseResponse is the first NDJSON line returned by POST /lease.
type LeaseResponse struct {
	OK       bool   `json:"ok"`
	PID      int    `json:"pid,omitempty"`
	Port     string `json:"port,omitempty"`
	Refused  bool   `json:"refused,omitempty"`
	Draining bool   `json:"draining,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SessionsResponse is the GET /sessions payload.
type SessionsResponse struct {
	Sessions map[string]string `json:"sessions"`
}

// EvictRequest is the POST /evict request body.
type EvictRequest struct {
	Profile string `json:"profile"`
}

// AmbientProxyFingerprint hashes the process's ambient proxy variables so an
// auto-spawned daemon is replaced when a later launch changes proxy or NO_PROXY
// settings, without ever exposing proxy credentials over /health.
func AmbientProxyFingerprint() string {
	h := sha256.New()
	for _, k := range profile.SessionProxyEnv {
		v, ok := os.LookupEnv(k)
		if ok {
			fmt.Fprintf(h, "%s=1:%s\x00", k, v)
		} else {
			fmt.Fprintf(h, "%s=0:\x00", k)
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// DaemonRunDir returns the daemon's runtime directory under stateDir.
func DaemonRunDir(stateDir string) string {
	return filepath.Join(stateDir, "run")
}

// DaemonRecordPath returns the daemon descriptor path under stateDir.
func DaemonRecordPath(stateDir string) string {
	return filepath.Join(DaemonRunDir(stateDir), "daemon.json")
}

// DaemonLockPath returns the daemon startup lock path under stateDir.
func DaemonLockPath(stateDir string) string {
	return filepath.Join(DaemonRunDir(stateDir), "daemon.start.lock")
}

// DaemonLogPath returns the auto-spawned daemon log path under stateDir.
func DaemonLogPath(stateDir string) string {
	return filepath.Join(DaemonRunDir(stateDir), "daemon.log")
}

// DaemonSupervisedPath returns the marker path recording that a supervised
// `ccmorph serve` owns the daemon socket.
func DaemonSupervisedPath(stateDir string) string {
	return filepath.Join(DaemonRunDir(stateDir), "daemon.supervised")
}

// DaemonSocketPath returns a deterministic owner-only Unix socket path for
// stateDir that stays within macOS's 104-byte sun_path bound even inside deep
// test temp directories.
func DaemonSocketPath(stateDir string) string {
	real := paths.Resolve(stateDir)
	direct := filepath.Join(real, "run", "daemon.sock")
	if len(direct) <= maxUnixSockPathLen {
		return direct
	}
	sum := sha256.Sum256([]byte(real))
	tag := hex.EncodeToString(sum[:8])
	inTmp := filepath.Join(os.TempDir(), "ccmd-"+tag+".sock")
	if len(inTmp) <= maxUnixSockPathLen {
		return inTmp
	}
	return filepath.Join("/tmp", "ccmd-"+tag+".sock")
}

// DaemonLease is one held lease on a profile served by the single daemon (or,
// for a script-double core, a private adapter process).
type DaemonLease struct {
	PID     int
	Port    string
	Native  bool
	Refused bool
	Log     string
	Daemon  bool

	lost    <-chan struct{}
	closeFn func()
	once    sync.Once
}

// NewPrivateLease builds a lease for a private adapter process (script-double
// core fallback), released by closeFn.
func NewPrivateLease(pid int, port string, native, refused bool, logPath string, closeFn func()) *DaemonLease {
	return &DaemonLease{
		PID:     pid,
		Port:    port,
		Native:  native,
		Refused: refused,
		Log:     logPath,
		closeFn: closeFn,
	}
}

// NewDaemonLease builds a lease backed by an already-open daemon stream.
// lost is closed when the daemon side of the lease closes; closeFn releases it.
func NewDaemonLease(pid int, port string, lost <-chan struct{}, closeFn func()) *DaemonLease {
	return &DaemonLease{
		PID:     pid,
		Port:    port,
		Daemon:  true,
		lost:    lost,
		closeFn: closeFn,
	}
}

// Dead reports whether the daemon or process holding this lease is gone. For a
// daemon.sock lease, EOF on the open /lease stream signals shutdown or restart
// immediately (even before OS PID reaping or in-process restarts).
func (l *DaemonLease) Dead() bool {
	if l == nil {
		return false
	}
	if l.lost != nil {
		select {
		case <-l.lost:
			return true
		default:
			return false
		}
	}
	return l.PID > 0 && proc.Probe(l.PID) == proc.Gone
}

// Lost returns the channel closed when a daemon lease's stream ends, or nil
// for leases without a live stream.
func (l *DaemonLease) Lost() <-chan struct{} {
	if l == nil {
		return nil
	}
	return l.lost
}

// Close releases the lease.
func (l *DaemonLease) Close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.closeFn != nil {
			l.closeFn()
		}
	})
}

func unixClient(sockPath string, timeout time.Duration) (*http.Client, *http.Transport) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Transport: tr, Timeout: timeout}, tr
}

// ProbeDaemonHealth queries the daemon's /health endpoint over daemon.sock.
func ProbeDaemonHealth(sockPath string) (DaemonHealth, error) {
	var h DaemonHealth
	cl, tr := unixClient(sockPath, 2*time.Second)
	defer tr.CloseIdleConnections()
	resp, err := cl.Get("http://daemon/health")
	if err != nil {
		return h, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return h, fmt.Errorf("health status %d", resp.StatusCode)
	}
	err = json.NewDecoder(resp.Body).Decode(&h)
	return h, err
}

// SendDaemonDrain asks the daemon on sockPath to unlink its socket and finish
// existing leases before exiting.
func SendDaemonDrain(sockPath string) error {
	cl, tr := unixClient(sockPath, 2*time.Second)
	defer tr.CloseIdleConnections()
	resp, err := cl.Post("http://daemon/drain", "application/json", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// DaemonSessions returns the launcher-PID -> profile map of active session
// leases, or nil when the daemon is unreachable.
func DaemonSessions(stateDir string) map[string]string {
	if stateDir == "" {
		return nil
	}
	sockPath := DaemonSocketPath(stateDir)
	cl, tr := unixClient(sockPath, 500*time.Millisecond)
	defer tr.CloseIdleConnections()
	resp, err := cl.Get("http://daemon/sessions")
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out SessionsResponse
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return nil
	}
	return out.Sessions
}

// EvictDaemonProfile removes a profile from the daemon's active pool.
func EvictDaemonProfile(stateDir, name string) {
	if stateDir == "" || name == "" {
		return
	}
	sockPath := DaemonSocketPath(stateDir)
	body, _ := json.Marshal(EvictRequest{Profile: name})
	cl, tr := unixClient(sockPath, 1*time.Second)
	defer tr.CloseIdleConnections()
	resp, err := cl.Post("http://daemon/evict", "application/json", bytes.NewReader(body))
	if err != nil {
		return
	}
	resp.Body.Close()
}

func withEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if len(entry) >= len(prefix) && entry[:len(prefix)] == prefix {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+val)
}

func waitSocketGone(sockPath string, timeout time.Duration) {
	dl := time.Now().Add(timeout)
	for time.Now().Before(dl) {
		if _, err := os.Stat(sockPath); os.IsNotExist(err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// EnsureDaemonRunning returns the daemon socket path, reusing a healthy daemon
// with the same binary and ambient proxy fingerprint or spawning one.
func EnsureDaemonRunning(core, stateDir, profileDirs string) (string, error) {
	sockPath := DaemonSocketPath(stateDir)
	wantBin := bridge.CurrentCoreIdentity()
	if core != "" {
		wantBin = bridge.BinaryIdentity(core)
	}
	wantProxy := AmbientProxyFingerprint()
	reusable := func(h DaemonHealth) bool {
		return h.Supervised || (h.Binary == wantBin && h.ProxyEnv == wantProxy)
	}
	sawSupervisedDraining := false
	if h, err := ProbeDaemonHealth(sockPath); err == nil {
		if !h.Draining {
			if reusable(h) {
				return sockPath, nil
			}
		} else if h.Supervised {
			sawSupervisedDraining = true
		}
	}

	// If a supervised `ccmorph serve` previously owned daemon.sock (or is
	// mid-drain), wait briefly BEFORE taking DaemonLockPath so the supervisor's
	// replacement `ccmorph serve` can acquire DaemonLockPath in StartControl
	// without deadlocking against this poll.
	supPath := DaemonSupervisedPath(stateDir)
	if (paths.Exists(supPath) || sawSupervisedDraining) && supervisedRestartGrace > 0 {
		dl := time.Now().Add(supervisedRestartGrace)
		for time.Now().Before(dl) {
			if h, err := ProbeDaemonHealth(sockPath); err == nil && !h.Draining && reusable(h) {
				return sockPath, nil
			}
			time.Sleep(40 * time.Millisecond)
		}
	}

	if err := os.MkdirAll(DaemonRunDir(stateDir), 0o700); err != nil {
		return "", err
	}
	lockPath := DaemonLockPath(stateDir)
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer lf.Close()
	for {
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return "", err
		}
		break
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	// Re-check under the startup lock.
	if h, err := ProbeDaemonHealth(sockPath); err == nil {
		if !h.Draining {
			if reusable(h) {
				return sockPath, nil
			}
			// Auto-spawned daemon running an older binary or stale ambient proxy
			// environment: drain it so existing sessions finish cleanly while our
			// new daemon takes daemon.sock.
			_ = SendDaemonDrain(sockPath)
			waitSocketGone(sockPath, 2*time.Second)
		} else {
			waitSocketGone(sockPath, 2*time.Second)
			if h2, err := ProbeDaemonHealth(sockPath); err == nil && !h2.Draining && reusable(h2) {
				return sockPath, nil
			}
		}
	}
	_ = os.Remove(supPath)

	logPath := DaemonLogPath(stateDir)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		logFile, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	if logFile != nil {
		defer logFile.Close()
	}
	devNull, _ := os.Open(os.DevNull)
	if devNull != nil {
		defer devNull.Close()
	}

	cmd := exec.Command(core, "daemon", "--state-dir", stateDir, "--profile-dirs", profileDirs)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.ExtraFiles = []*os.File{lf}
	cmd.Env = withEnvVar(os.Environ(), DaemonLockFDEnv, "3")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()

	deadline := time.Now().Add(daemonStartTimeout)
	pollCl, pollTr := unixClient(sockPath, 2*time.Second)
	defer pollTr.CloseIdleConnections()
	for time.Now().Before(deadline) {
		if resp, err := pollCl.Get("http://daemon/health"); err == nil {
			var h DaemonHealth
			ok := resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&h) == nil
			resp.Body.Close()
			if ok && !h.Draining {
				return sockPath, nil
			}
		}
		select {
		case <-died:
			return "", fmt.Errorf("daemon exited before readiness (see %s)", logPath)
		case <-time.After(30 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("daemon did not become ready within %ds (see %s)", int(daemonStartTimeout.Seconds()), logPath)
}

// AcquireDaemonLease acquires a gateway route lease from the single daemon,
// spawning it when necessary. The returned lease stays alive until Close is
// called or the daemon's stream ends (Dead/Lost).
func AcquireDaemonLease(core, stateDir, profileDirs, profileName, model, role string, launcherPID int, errw io.Writer) (*DaemonLease, bool) {
	if errw == nil {
		errw = io.Discard
	}
	logPath := DaemonLogPath(stateDir)
	bare := modelid.TrimWindowMarker(model)
	payload, _ := json.Marshal(LeaseRequest{
		Profile:     profileName,
		Model:       bare,
		Role:        role,
		LauncherPID: launcherPID,
	})
	var lastErr string
	const maxAttempts = 5
	retryWait := 50 * time.Millisecond
	for attempt := range maxAttempts {
		sockPath, err := EnsureDaemonRunning(core, stateDir, profileDirs)
		if err != nil {
			fmt.Fprintf(errw, "ccmorph: '%s': %v\n", profileName, err)
			return &DaemonLease{Log: logPath}, false
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
			DisableKeepAlives:     true,
			ResponseHeaderTimeout: wire.AdapterReadyLimit(),
		}
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/lease", bytes.NewReader(payload))
		if err != nil {
			cancel()
			tr.CloseIdleConnections()
			fmt.Fprintf(errw, "ccmorph: '%s': daemon lease request failed: %v\n", profileName, err)
			return &DaemonLease{Log: logPath}, false
		}
		req.Header.Set("Content-Type", "application/json")
		cl := &http.Client{Transport: tr}
		resp, err := cl.Do(req)
		if err != nil {
			cancel()
			tr.CloseIdleConnections()
			lastErr = fmt.Sprintf("ccmorph: '%s': daemon lease failed: %v", profileName, err)
			if attempt+1 < maxAttempts {
				time.Sleep(retryWait)
				retryWait *= 2
				continue
			}
			fmt.Fprintln(errw, lastErr)
			return &DaemonLease{Log: logPath}, false
		}
		if resp.StatusCode == http.StatusServiceUnavailable || resp.Header.Get("X-Ccmorph-Draining") == "1" {
			cancel()
			resp.Body.Close()
			tr.CloseIdleConnections()
			lastErr = fmt.Sprintf("ccmorph: '%s': daemon draining", profileName)
			if attempt+1 < maxAttempts {
				time.Sleep(retryWait)
				retryWait *= 2
				continue
			}
			fmt.Fprintln(errw, lastErr)
			return &DaemonLease{Log: logPath}, false
		}
		br := bufio.NewReader(resp.Body)
		line, err := br.ReadBytes('\n')
		if err != nil {
			cancel()
			resp.Body.Close()
			tr.CloseIdleConnections()
			lastErr = fmt.Sprintf("ccmorph: '%s': daemon closed before readiness.", profileName)
			if attempt+1 < maxAttempts {
				time.Sleep(retryWait)
				retryWait *= 2
				continue
			}
			fmt.Fprintln(errw, lastErr)
			return &DaemonLease{Log: logPath}, false
		}
		var lr LeaseResponse
		if err := json.Unmarshal(line, &lr); err != nil {
			cancel()
			resp.Body.Close()
			tr.CloseIdleConnections()
			fmt.Fprintf(errw, "ccmorph: '%s': invalid daemon response: %v\n", profileName, err)
			return &DaemonLease{Log: logPath}, false
		}
		if !lr.OK {
			cancel()
			resp.Body.Close()
			tr.CloseIdleConnections()
			if lr.Draining {
				lastErr = fmt.Sprintf("ccmorph: '%s': daemon draining", profileName)
				if attempt+1 < maxAttempts {
					time.Sleep(retryWait)
					retryWait *= 2
					continue
				}
				fmt.Fprintln(errw, lastErr)
				return &DaemonLease{Log: logPath}, false
			}
			if lr.Error != "" {
				fmt.Fprintln(errw, "ccmorph: "+lr.Error)
			} else {
				fmt.Fprintf(errw, "ccmorph: '%s': adapter did not start.\n", profileName)
			}
			return &DaemonLease{Refused: lr.Refused, Log: logPath}, false
		}
		lost := make(chan struct{})
		go func() {
			defer func() {
				resp.Body.Close()
				tr.CloseIdleConnections()
				close(lost)
			}()
			_, _ = io.Copy(io.Discard, br)
		}()
		return &DaemonLease{
			PID:    lr.PID,
			Port:   lr.Port,
			Log:    logPath,
			Daemon: true,
			lost:   lost,
			closeFn: func() {
				cancel()
				<-lost
			},
		}, true
	}
	fmt.Fprintln(errw, lastErr)
	return &DaemonLease{Log: logPath}, false
}

// DaemonSessionProfile returns the profile of the session lease held for
// launcherPID, or "" when none is recorded.
func DaemonSessionProfile(stateDir string, launcherPID int) string {
	if stateDir == "" || launcherPID <= 0 {
		return ""
	}
	sessions := DaemonSessions(stateDir)
	if len(sessions) == 0 {
		return ""
	}
	return sessions[strconv.Itoa(launcherPID)]
}
