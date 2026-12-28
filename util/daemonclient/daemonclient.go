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

	// RoleSession and RoleSubagent are the typed LeaseRequest.Role values.
	RoleSession  = "session"
	RoleSubagent = "subagent"
)

// supervisedRestartGrace is how long EnsureDaemonRunning polls for a supervised
// `ccmorph serve` replacement to rebind daemon.sock after an expected restart
// before falling back to auto-spawning an unsupervised daemon.
var (
	supervisedRestartGrace = 2500 * time.Millisecond
	leaseProgressTick      = 1 * time.Second
)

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
	OK         bool   `json:"ok"`
	PID        int    `json:"pid,omitempty"`
	Port       string `json:"port,omitempty"`
	Native     bool   `json:"native,omitempty"`
	Supervised bool   `json:"supervised,omitempty"`
	Refused    bool   `json:"refused,omitempty"`
	Draining   bool   `json:"draining,omitempty"`
	Error      string `json:"error,omitempty"`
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

// resolveStateDir canonicalizes p even when leaf directories do not exist yet,
// matching os.path.realpath so DaemonSocketPath returns the same path before
// and after MkdirAll under symlinked parents like macOS /var -> /private/var.
func resolveStateDir(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return paths.Resolve(p)
	}
	cur := abs
	var tail []string
	for {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, r)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// DaemonSocketPath returns a deterministic owner-only Unix socket path for
// stateDir that stays within macOS's 104-byte sun_path bound even inside deep
// test temp directories.
func DaemonSocketPath(stateDir string) string {
	real := resolveStateDir(stateDir)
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

// DaemonLease is one held lease on a profile served by the single daemon.
type DaemonLease struct {
	PID        int
	Port       string
	Native     bool
	Supervised bool
	Refused    bool
	Log        string
	Daemon     bool

	lost    <-chan struct{}
	closeFn func()
	once    sync.Once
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

func unixClient(sockPath string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

// ProbeDaemonHealth queries the daemon's /health endpoint over daemon.sock.
func ProbeDaemonHealth(sockPath string) (DaemonHealth, error) {
	var h DaemonHealth
	cl := unixClient(sockPath, 2*time.Second)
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
	cl := unixClient(sockPath, 2*time.Second)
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
	cl := unixClient(sockPath, 500*time.Millisecond)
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
	cl := unixClient(sockPath, 1*time.Second)
	resp, err := cl.Post("http://daemon/evict", "application/json", bytes.NewReader(body))
	if err != nil {
		return
	}
	resp.Body.Close()
}

// WaitSocketGone polls until sockPath disappears or timeout elapses.
func WaitSocketGone(sockPath string, timeout time.Duration) {
	dl := time.Now().Add(timeout)
	for time.Now().Before(dl) {
		if _, err := os.Stat(sockPath); os.IsNotExist(err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func probeReusable(sockPath string, reusable func(DaemonHealth) bool) (ok bool, supervisedDraining bool) {
	h, err := ProbeDaemonHealth(sockPath)
	if err != nil {
		return false, false
	}
	if !h.Draining {
		return reusable(h), false
	}
	return false, h.Supervised
}

func waitSupervisedRestart(sockPath string, reusable func(DaemonHealth) bool) bool {
	if supervisedRestartGrace <= 0 {
		return false
	}
	dl := time.Now().Add(supervisedRestartGrace)
	for time.Now().Before(dl) {
		if ok, _ := probeReusable(sockPath, reusable); ok {
			return true
		}
		time.Sleep(40 * time.Millisecond)
	}
	return false
}

// LockStartup acquires an exclusive flock on DaemonLockPath under stateDir,
// retrying on EINTR. Callers invoke unlock when startup completes.
func LockStartup(stateDir string) (*os.File, func(), error) {
	if err := os.MkdirAll(DaemonRunDir(stateDir), 0o700); err != nil {
		return nil, nil, err
	}
	lf, err := os.OpenFile(DaemonLockPath(stateDir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	for {
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			_ = lf.Close()
			return nil, nil, err
		}
		break
	}
	return lf, func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}, nil
}

func recheckUnderLock(sockPath string, reusable func(DaemonHealth) bool) bool {
	h, err := ProbeDaemonHealth(sockPath)
	if err != nil {
		return false
	}
	if !h.Draining {
		if reusable(h) {
			return true
		}
		// Auto-spawned daemon running an older binary or stale ambient proxy
		// environment: drain it so existing sessions finish cleanly while our
		// new daemon takes daemon.sock.
		_ = SendDaemonDrain(sockPath)
		WaitSocketGone(sockPath, 2*time.Second)
		return false
	}
	WaitSocketGone(sockPath, 2*time.Second)
	ok, _ := probeReusable(sockPath, reusable)
	return ok
}

func spawnDaemonChild(core, stateDir, profileDirs string, lf *os.File) (<-chan struct{}, string, error) {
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
	cmd.Env = wire.WithEnvVar(os.Environ(), DaemonLockFDEnv, "3")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, logPath, err
	}
	died := make(chan struct{})
	go func() { _ = cmd.Wait(); close(died) }()
	return died, logPath, nil
}

func waitDaemonReady(sockPath, logPath string, died <-chan struct{}) error {
	deadline := time.Now().Add(daemonStartTimeout)
	pollCl := unixClient(sockPath, 2*time.Second)
	for time.Now().Before(deadline) {
		if resp, err := pollCl.Get("http://daemon/health"); err == nil {
			var h DaemonHealth
			ok := resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&h) == nil
			resp.Body.Close()
			if ok && !h.Draining {
				return nil
			}
		}
		select {
		case <-died:
			return fmt.Errorf("daemon exited before readiness (see %s)", logPath)
		case <-time.After(30 * time.Millisecond):
		}
	}
	return fmt.Errorf("daemon did not become ready within %ds (see %s)", int(daemonStartTimeout.Seconds()), logPath)
}

func desiredCoreIdentity(core string) string {
	if core != "" {
		return bridge.BinaryIdentity(core)
	}
	return bridge.CurrentCoreIdentity()
}

// EnsureDaemonRunning returns the daemon socket path, reusing a healthy daemon
// with the same binary and ambient proxy fingerprint or spawning one.
func EnsureDaemonRunning(core, stateDir, profileDirs string) (string, error) {
	return ensureDaemonRunning(core, stateDir, profileDirs, desiredCoreIdentity(core), AmbientProxyFingerprint())
}

func ensureDaemonRunning(core, stateDir, profileDirs, wantBin, wantProxy string) (string, error) {
	sockPath := DaemonSocketPath(stateDir)
	reusable := func(h DaemonHealth) bool {
		return h.Supervised || (h.Binary == wantBin && h.ProxyEnv == wantProxy)
	}
	ok, sawSupervisedDraining := probeReusable(sockPath, reusable)
	if ok {
		return sockPath, nil
	}

	// If a supervised `ccmorph serve` previously owned daemon.sock (or is
	// mid-drain), wait briefly BEFORE taking DaemonLockPath so the supervisor's
	// replacement `ccmorph serve` can acquire DaemonLockPath in StartControl
	// without deadlocking against this poll.
	supPath := DaemonSupervisedPath(stateDir)
	if (paths.Exists(supPath) || sawSupervisedDraining) && waitSupervisedRestart(sockPath, reusable) {
		return sockPath, nil
	}

	lf, unlock, err := LockStartup(stateDir)
	if err != nil {
		return "", err
	}
	defer unlock()

	if recheckUnderLock(sockPath, reusable) {
		return sockPath, nil
	}
	_ = os.Remove(supPath)

	died, logPath, err := spawnDaemonChild(core, stateDir, profileDirs, lf)
	if err != nil {
		return "", err
	}
	if err := waitDaemonReady(sockPath, logPath, died); err != nil {
		return "", err
	}
	return sockPath, nil
}

func startLeaseProgress(errw io.Writer, profileName, bare string) func() {
	if errw == nil || errw == io.Discard {
		return func() {}
	}
	label := profileName
	if bare != "" {
		label += " (" + bare + ")"
	}
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(leaseProgressTick)
		defer tick.Stop()
		waited := 0
		for {
			select {
			case <-stopCh:
				return
			case <-tick.C:
				waited++
				if waited == 1 {
					fmt.Fprintf(errw, "ccmorph: Starting adapter for '%s'…\n", label)
				} else if waited%5 == 0 {
					fmt.Fprintf(errw, "ccmorph: Waiting for '%s' adapter (%ds); Ctrl-C to cancel.\n", profileName, waited)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-done
		})
	}
}

type leaseAttempt struct {
	lease  *DaemonLease
	ok     bool
	retry  bool
	errMsg string
}

func attemptDaemonLease(sockPath, logPath, profileName string, payload []byte) leaseAttempt {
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
		return leaseAttempt{lease: &DaemonLease{Log: logPath}, errMsg: fmt.Sprintf("ccmorph: '%s': daemon lease request failed: %v", profileName, err)}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		cancel()
		tr.CloseIdleConnections()
		return leaseAttempt{lease: &DaemonLease{Log: logPath}, retry: true, errMsg: fmt.Sprintf("ccmorph: '%s': daemon lease failed: %v", profileName, err)}
	}
	if resp.StatusCode == http.StatusServiceUnavailable || resp.Header.Get("X-Ccmorph-Draining") == "1" {
		cancel()
		resp.Body.Close()
		tr.CloseIdleConnections()
		return leaseAttempt{lease: &DaemonLease{Log: logPath}, retry: true, errMsg: fmt.Sprintf("ccmorph: '%s': daemon draining", profileName)}
	}
	return readLeaseResponse(resp, tr, cancel, logPath, profileName)
}

func readLeaseResponse(resp *http.Response, tr *http.Transport, cancel context.CancelFunc, logPath, profileName string) leaseAttempt {
	cleanup := func() {
		cancel()
		resp.Body.Close()
		tr.CloseIdleConnections()
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadBytes('\n')
	if err != nil {
		cleanup()
		return leaseAttempt{lease: &DaemonLease{Log: logPath}, retry: true, errMsg: fmt.Sprintf("ccmorph: '%s': daemon closed before readiness.", profileName)}
	}
	var lr LeaseResponse
	if err := json.Unmarshal(line, &lr); err != nil {
		cleanup()
		return leaseAttempt{lease: &DaemonLease{Log: logPath}, errMsg: fmt.Sprintf("ccmorph: '%s': invalid daemon response: %v", profileName, err)}
	}
	if !lr.OK {
		cleanup()
		if lr.Draining {
			return leaseAttempt{lease: &DaemonLease{Log: logPath}, retry: true, errMsg: fmt.Sprintf("ccmorph: '%s': daemon draining", profileName)}
		}
		msg := fmt.Sprintf("ccmorph: '%s': adapter did not start.", profileName)
		if lr.Error != "" {
			msg = "ccmorph: " + lr.Error
		}
		return leaseAttempt{lease: &DaemonLease{Refused: lr.Refused, Log: logPath}, errMsg: msg}
	}
	if lr.Native {
		cleanup()
		closedCh := make(chan struct{})
		close(closedCh)
		return leaseAttempt{
			lease: &DaemonLease{PID: lr.PID, Port: lr.Port, Native: true, Log: logPath, lost: closedCh},
			ok:    true,
		}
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
	return leaseAttempt{
		lease: &DaemonLease{
			PID:        lr.PID,
			Port:       lr.Port,
			Supervised: lr.Supervised,
			Log:        logPath,
			Daemon:     true,
			lost:       lost,
			closeFn: func() {
				cancel()
				<-lost
			},
		},
		ok: true,
	}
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
	stopProgress := startLeaseProgress(errw, profileName, bare)
	defer stopProgress()

	wantBin := desiredCoreIdentity(core)
	wantProxy := AmbientProxyFingerprint()
	const maxAttempts = 5
	retryWait := 50 * time.Millisecond
	for attempt := range maxAttempts {
		sockPath, err := ensureDaemonRunning(core, stateDir, profileDirs, wantBin, wantProxy)
		if err != nil {
			stopProgress()
			fmt.Fprintf(errw, "ccmorph: '%s': %v\n", profileName, err)
			return &DaemonLease{Log: logPath}, false
		}
		res := attemptDaemonLease(sockPath, logPath, profileName, payload)
		if res.ok {
			return res.lease, true
		}
		if res.retry && attempt+1 < maxAttempts {
			time.Sleep(retryWait)
			retryWait *= 2
			continue
		}
		stopProgress()
		fmt.Fprintln(errw, res.errMsg)
		return res.lease, false
	}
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
