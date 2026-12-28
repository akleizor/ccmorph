// Package gatewayd owns ccmorph's single in-process gateway daemon (`ccmorph-core daemon`)
// and multi-profile HTTP gateway server (`ccmorph serve`).
package gatewayd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

const (
	defaultSupervisedProfileIdle = 10 * time.Minute
	defaultAutoProfileIdle       = 60 * time.Second
	defaultAutoDaemonIdle        = 30 * time.Second
	daemonShutdownTimeout        = 5 * time.Second
	daemonDrainShutdownTimeout   = 1 * time.Second
)

var (
	errDaemonDraining = errors.New("daemon draining")
	daemonCoreID      = bridge.CurrentCoreIdentity
)

func currentVersion() string {
	v, _, _ := strings.Cut(daemonCoreID(), "|")
	return v
}

type evictGate struct {
	timer *time.Timer
	gen   uint64
}

func (g *evictGate) cancel() {
	if g.timer != nil {
		g.timer.Stop()
		g.timer = nil
	}
	g.gen++
}

type daemonProfile struct {
	name    string
	model   string
	stamp   confStamp
	once    sync.Once
	inst    *adapter.Instance
	err     error
	at      time.Time
	leases  int
	evicted bool
	evict   evictGate
}

type activeLease struct {
	dp          *daemonProfile
	profile     string
	role        string
	launcherPID int
}

// Server is the single in-process gateway daemon for one ccmorph state
// directory. It manages one in-process adapter.Instance (shim + translator) per
// active gateway profile, tracks live session leases over a private Unix socket
// (no route-hold children or flock files), and powers both `ccmorph serve` and
// local `ccmorph run` / subagent launches.
type Server struct {
	stateDir        string
	profileDirs     string
	sockPath        string
	binID           string
	binPath         string
	proxyEnv        string
	supervised      bool
	idleProfile     time.Duration
	idleDaemon      time.Duration
	shutdownTimeout time.Duration
	logf            func(format string, args ...any)

	mu        sync.Mutex
	profiles  map[string]*daemonProfile
	leases    map[uint64]*activeLease
	nextLease uint64
	draining  bool
	closed    bool
	evict     evictGate

	// For profiles resolved by `ccmorph serve` (stamp-cached conf metadata + non-gateway targets).
	confMeta  map[string]*cachedConfMeta
	nonGW     map[string]*nonGWTarget
	bridges   []heldBridge
	sockBound bool
	sockInfo  os.FileInfo
	ln        net.Listener
	srv       *http.Server
	done      chan struct{}
	closeOnce sync.Once
	startInst func(adapter.InstanceOptions) (*adapter.Instance, error)
	// versionProbe asks the executable at a path which release it is
	// (bridge.BinaryFileVersion); tests inject a fake to vary the installed
	// release without building two binaries (GH-2209).
	versionProbe func(string) string
}

// NewServer constructs a daemon Server for stateDir.
func NewServer(stateDir, profileDirs string, supervised bool, logf func(string, ...any)) *Server {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if profileDirs == "" {
		profileDirs = filepath.Join(stateDir, "profiles")
	}
	profIdle := defaultAutoProfileIdle
	daemonIdle := defaultAutoDaemonIdle
	if supervised {
		profIdle = defaultSupervisedProfileIdle
		daemonIdle = 0
	}
	binPath, _ := os.Executable()
	return &Server{
		stateDir:     stateDir,
		profileDirs:  profileDirs,
		sockPath:     daemonclient.DaemonSocketPath(stateDir),
		binID:        daemonCoreID(),
		binPath:      binPath,
		versionProbe: bridge.BinaryFileVersion,
		proxyEnv:     daemonclient.AmbientProxyFingerprint(),
		supervised:   supervised,
		idleProfile:  profIdle,
		idleDaemon:   daemonIdle,
		logf:         logf,
		profiles:     map[string]*daemonProfile{},
		leases:       map[uint64]*activeLease{},
		confMeta:     map[string]*cachedConfMeta{},
		nonGW:        map[string]*nonGWTarget{},
		done:         make(chan struct{}),
		startInst:    adapter.StartInstance,
	}
}

// SetStartInst overrides adapter instance creation (used by tests).
func (d *Server) SetStartInst(fn func(adapter.InstanceOptions) (*adapter.Instance, error)) {
	d.mu.Lock()
	d.startInst = fn
	d.mu.Unlock()
}

// acquireControlLock serializes socket probe/drain/unlink/bind across processes
// via DaemonLockPath. When EnsureDaemonRunning spawns an auto-daemon child, it
// passes its already-flocked open file description via CCMORPH_DAEMON_LOCK_FD;
// the child recognizes the matching file and closes only its own duplicated fd
// on return (without LOCK_UN) so the parent retains lock ownership through its
// readiness probe and neither side deadlocks.
func (d *Server) acquireControlLock() (func(), error) {
	lockPath := daemonclient.DaemonLockPath(d.stateDir)
	if raw := os.Getenv(daemonclient.DaemonLockFDEnv); raw != "" {
		_ = os.Unsetenv(daemonclient.DaemonLockFDEnv)
		if fd, err := strconv.Atoi(raw); err == nil && fd >= 3 {
			var fdSt syscall.Stat_t
			if err := syscall.Fstat(fd, &fdSt); err == nil {
				if fi, err := os.Stat(lockPath); err == nil {
					if lockSt, ok := fi.Sys().(*syscall.Stat_t); ok && fdSt.Dev == lockSt.Dev && fdSt.Ino == lockSt.Ino {
						return func() { _ = syscall.Close(fd) }, nil
					}
				}
			}
		}
	}
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			_ = lf.Close()
			return nil, err
		}
		break
	}
	return func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}, nil
}

func (d *Server) armIdleDaemonLocked() {
	if d.closed || d.draining || d.supervised || d.idleDaemon <= 0 || len(d.leases) != 0 {
		return
	}
	d.evict.cancel()
	gen := d.evict.gen
	d.evict.timer = time.AfterFunc(d.idleDaemon, func() {
		d.expireIdleDaemon(gen)
	})
}

func (d *Server) ensureIdleDaemonArmed() {
	d.mu.Lock()
	if d.evict.timer == nil {
		d.armIdleDaemonLocked()
	}
	d.mu.Unlock()
}

// StartControl binds the daemon's private Unix control socket. When supervised
// (`ccmorph serve`) and another healthy supervised daemon with the same binary
// already owns the socket, StartControl returns nil without clobbering it so
// multiple `ccmorph serve` instances on one state dir coexist cleanly.
func (d *Server) StartControl() error {
	if err := os.MkdirAll(daemonclient.DaemonRunDir(d.stateDir), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.sockPath), 0o700); err != nil {
		return err
	}
	unlock, err := d.acquireControlLock()
	if err != nil {
		return err
	}
	defer unlock()

	if h, err := daemonclient.ProbeDaemonHealth(d.sockPath); err == nil {
		if d.supervised && h.Supervised && h.Binary == d.binID {
			return nil
		}
		if !h.Supervised || h.Binary != d.binID {
			_ = daemonclient.SendDaemonDrain(d.sockPath)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(d.sockPath); os.IsNotExist(err) {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
		}
	}
	_ = os.Remove(d.sockPath)
	ln, err := net.Listen("unix", d.sockPath)
	if err != nil {
		return err
	}
	// A replacement daemon may bind d.sockPath before this listener closes
	// (Drain unlinks first, then closes). Let unlinkOwnedSocketLocked remove
	// only the socket this daemon bound instead of net's path unlink on close.
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = os.Chmod(d.sockPath, 0o600)
	info, _ := os.Stat(d.sockPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", d.handleHealth)
	mux.HandleFunc("/lease", d.handleLease)
	mux.HandleFunc("/sessions", d.handleSessions)
	mux.HandleFunc("/evict", d.handleEvict)
	mux.HandleFunc("/drain", d.handleDrain)

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	d.mu.Lock()
	d.ln = ln
	d.sockInfo = info
	d.sockBound = true
	d.srv = srv
	d.mu.Unlock()

	d.writeControlRecords()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.mu.Lock()
			intentional := d.draining || d.closed
			d.mu.Unlock()
			if !intentional {
				d.logf("control socket serve failed: %v", err)
				d.Close()
			}
		}
	}()

	d.mu.Lock()
	d.armIdleDaemonLocked()
	d.mu.Unlock()
	return nil
}

func (d *Server) writeControlRecords() {
	rec, _ := json.Marshal(daemonclient.DaemonRecord{
		PID:        os.Getpid(),
		Socket:     d.sockPath,
		Binary:     d.binID,
		Version:    currentVersion(),
		Supervised: d.supervised,
	})
	_ = paths.AtomicWrite(paths.WriteIn{
		Path: daemonclient.DaemonRecordPath(d.stateDir),
		Temp: ".daemon-",
		Data: append(rec, '\n'),
		Mode: 0o600,
	})
	if d.supervised {
		_ = paths.AtomicWrite(paths.WriteIn{
			Path: daemonclient.DaemonSupervisedPath(d.stateDir),
			Temp: ".daemon-sup-",
			Data: []byte(strconv.Itoa(os.Getpid()) + "\n"),
			Mode: 0o600,
		})
	} else {
		_ = os.Remove(daemonclient.DaemonSupervisedPath(d.stateDir))
	}
}

// Done is closed when the daemon shuts down (idle exit, drain completion, or Close).
func (d *Server) Done() <-chan struct{} { return d.done }

func (d *Server) unlinkOwnedSocketLocked() {
	if !d.sockBound {
		return
	}
	d.sockBound = false
	if d.sockInfo != nil {
		if cur, err := os.Stat(d.sockPath); err == nil && os.SameFile(d.sockInfo, cur) {
			_ = os.Remove(d.sockPath)
		}
	}
	if raw, err := os.ReadFile(daemonclient.DaemonRecordPath(d.stateDir)); err == nil {
		var rec daemonclient.DaemonRecord
		if json.Unmarshal(raw, &rec) == nil && rec.PID == os.Getpid() {
			_ = os.Remove(daemonclient.DaemonRecordPath(d.stateDir))
		}
	}
}

// Close shuts down the control socket, all in-process profile instances, and
// any provider bridges held by this daemon.
func (d *Server) Close() {
	d.closeOnce.Do(func() {
		d.mu.Lock()
		wasDraining := d.draining
		zeroLeases := len(d.leases) == 0
		shutdownTimeout := d.shutdownTimeout
		d.closed = true
		d.draining = true
		d.evict.cancel()
		d.unlinkOwnedSocketLocked()
		srv := d.srv
		ln := d.ln
		d.ln = nil
		var insts []*adapter.Instance
		for _, dp := range d.profiles {
			dp.evict.cancel()
			if dp.inst != nil {
				insts = append(insts, dp.inst)
				dp.inst = nil
			}
		}
		d.profiles = map[string]*daemonProfile{}
		d.confMeta = map[string]*cachedConfMeta{}
		bridges := d.bridges
		d.bridges = nil
		d.nonGW = map[string]*nonGWTarget{}
		d.mu.Unlock()

		close(d.done)
		if srv != nil {
			if shutdownTimeout <= 0 {
				if wasDraining && zeroLeases {
					shutdownTimeout = daemonDrainShutdownTimeout
				} else {
					shutdownTimeout = daemonShutdownTimeout
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			err := srv.Shutdown(ctx)
			cancel()
			if err != nil {
				_ = srv.Close()
			}
		}
		if ln != nil {
			_ = ln.Close()
		}
		for _, inst := range insts {
			inst.Close()
		}
		for _, hb := range bridges {
			hb.b.Release(hb.auth)
		}
	})
}

func (d *Server) statProfileStamp(name string) (confStamp, error) {
	if !profile.ValidName(name) {
		return confStamp{}, fmt.Errorf("invalid profile name %q", name)
	}
	confPath := filepath.Join(d.stateDir, name+".conf")
	st, err := os.Stat(confPath)
	if err != nil {
		d.Evict(name)
		if errors.Is(err, os.ErrNotExist) {
			return confStamp{}, fmt.Errorf("profile %q: %w", name, os.ErrNotExist)
		}
		return confStamp{}, err
	}
	return confStamp{mtime: st.ModTime().UnixNano(), size: st.Size()}, nil
}

func profileNeedsRestart(dp *daemonProfile, model string, stamp confStamp) bool {
	if dp == nil || dp.stamp != stamp {
		return true
	}
	if dp.err != nil && (dp.model != model || time.Since(dp.at) > failureKept) {
		return true
	}
	return dp.inst != nil && !dp.inst.Alive()
}

func (d *Server) checkoutProfileLocked(name, model, role string, launcherPID int, stamp confStamp) (*daemonProfile, uint64, *adapter.Instance, error) {
	if d.closed || d.draining {
		return nil, 0, nil, errDaemonDraining
	}
	d.evict.cancel()
	var closeOld *adapter.Instance
	dp := d.profiles[name]
	if profileNeedsRestart(dp, model, stamp) {
		if dp != nil {
			dp.evicted = true
			dp.evict.cancel()
			if dp.leases == 0 && dp.inst != nil {
				closeOld = dp.inst
				dp.inst = nil
			}
		}
		dp = &daemonProfile{name: name, model: model, stamp: stamp}
		d.profiles[name] = dp
	}
	dp.evict.cancel()
	dp.leases++
	d.nextLease++
	id := d.nextLease
	d.leases[id] = &activeLease{
		dp:          dp,
		profile:     name,
		role:        role,
		launcherPID: launcherPID,
	}
	return dp, id, closeOld, nil
}

func (d *Server) ensureProfileStarted(dp *daemonProfile, name, model string) {
	dp.once.Do(func() {
		d.mu.Lock()
		start := d.startInst
		d.mu.Unlock()
		inst, startErr := start(adapter.InstanceOptions{
			Profile:     name,
			Model:       model,
			StateDir:    d.stateDir,
			ProfileDirs: d.profileDirs,
			Logf:        d.logf,
		})
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			if inst != nil {
				inst.Close()
			}
			return
		}
		dp.inst, dp.err, dp.at = inst, startErr, time.Now()
		d.mu.Unlock()
	})
}

// AcquireProfile obtains a lease on an in-process adapter instance for name,
// starting or restarting it when the profile conf changed or died.
func (d *Server) AcquireProfile(name, model, role string, launcherPID int) (uint64, string, error) {
	stamp, err := d.statProfileStamp(name)
	if err != nil {
		return 0, "", err
	}

	d.mu.Lock()
	dp, id, closeOld, err := d.checkoutProfileLocked(name, model, role, launcherPID, stamp)
	d.mu.Unlock()
	if err != nil {
		return 0, "", err
	}
	if closeOld != nil {
		closeOld.Close()
	}

	d.ensureProfileStarted(dp, name, model)

	d.mu.Lock()
	closed := d.closed
	inst, startErr := dp.inst, dp.err
	d.mu.Unlock()
	if closed {
		d.ReleaseLease(id)
		return 0, "", errDaemonDraining
	}
	if startErr != nil {
		d.ReleaseLease(id)
		return 0, "", startErr
	}
	if inst == nil || inst.Port <= 0 {
		d.ReleaseLease(id)
		return 0, "", fmt.Errorf("adapter for %s named no port", name)
	}
	return id, strconv.Itoa(inst.Port), nil
}

// ReleaseLease releases a lease previously granted by AcquireProfile.
func (d *Server) ReleaseLease(id uint64) {
	var (
		toClose     *adapter.Instance
		shouldClose bool
	)
	d.mu.Lock()
	lease, ok := d.leases[id]
	if !ok {
		d.mu.Unlock()
		return
	}
	delete(d.leases, id)
	dp := lease.dp
	if dp != nil {
		dp.leases--
		if dp.leases <= 0 {
			dp.leases = 0
			if dp.evicted {
				toClose = dp.inst
				dp.inst = nil
			} else if d.idleProfile > 0 {
				dp.evict.cancel()
				gen := dp.evict.gen
				name := dp.name
				dp.evict.timer = time.AfterFunc(d.idleProfile, func() {
					d.expireIdleProfile(name, dp, gen)
				})
			}
		}
	}
	if len(d.leases) == 0 && !d.closed {
		if d.draining {
			d.closed = true
			shouldClose = true
		} else if !d.supervised && d.idleDaemon > 0 {
			d.armIdleDaemonLocked()
		}
	}
	d.mu.Unlock()

	if toClose != nil {
		toClose.Close()
	}
	if shouldClose {
		go d.Close()
	}
}

func (d *Server) expireIdleProfile(name string, dp *daemonProfile, gen uint64) {
	var toClose *adapter.Instance
	d.mu.Lock()
	if !d.closed && d.profiles[name] == dp && dp.leases == 0 && dp.evict.gen == gen {
		delete(d.profiles, name)
		dp.evicted = true
		dp.evict.timer = nil
		toClose = dp.inst
		dp.inst = nil
	}
	d.mu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

func (d *Server) expireIdleDaemon(gen uint64) {
	d.mu.Lock()
	if d.closed || d.supervised || len(d.leases) != 0 || d.evict.gen != gen {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.draining = true
	d.mu.Unlock()
	d.Close()
}

// Evict removes name from the active profile pool, closing its instance immediately
// if idle or as soon as active leases release.
func (d *Server) Evict(name string) {
	var toClose *adapter.Instance
	d.mu.Lock()
	delete(d.confMeta, name)
	if dp := d.profiles[name]; dp != nil {
		dp.evicted = true
		dp.evict.cancel()
		delete(d.profiles, name)
		if dp.leases == 0 && dp.inst != nil {
			toClose = dp.inst
			dp.inst = nil
		}
	}
	if e := d.nonGW[name]; e != nil {
		e.evicted = true
		delete(d.nonGW, name)
	}
	d.mu.Unlock()
	if toClose != nil {
		toClose.Close()
	}
}

// Drain unlinks the control socket so a newer binary can bind immediately,
// keeping existing leases alive until they close, then exiting.
func (d *Server) Drain() {
	d.mu.Lock()
	d.draining = true
	d.unlinkOwnedSocketLocked()
	ln := d.ln
	d.ln = nil
	empty := len(d.leases) == 0
	if empty {
		d.closed = true
	}
	d.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if empty {
		go d.Close()
	}
}

func (d *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	names := make([]string, 0, len(d.profiles))
	for k := range d.profiles {
		names = append(names, k)
	}
	slices.Sort(names)
	h := daemonclient.DaemonHealth{
		PID:        os.Getpid(),
		Binary:     d.binID,
		ProxyEnv:   d.proxyEnv,
		Version:    currentVersion(),
		Supervised: d.supervised,
		Draining:   d.draining,
		Leases:     len(d.leases),
		Profiles:   names,
	}
	probe := d.versionProbe
	d.mu.Unlock()
	// GH-2209: the file at my own path may carry a newer release than the code
	// running (upgrade in place, supervised daemon never restarted). The
	// release is asked of the binary itself — my identity only ever stamps my
	// own version, which would tie every release comparison to mtime.
	h.Outdated = bridge.OnDiskBinaryOutdated(h.Binary, d.binPath, probe)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h)
}

func (d *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	sessions := map[string]string{}
	for _, l := range d.leases {
		if l.role == "session" && l.launcherPID > 0 {
			sessions[strconv.Itoa(l.launcherPID)] = l.profile
		}
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(daemonclient.SessionsResponse{Sessions: sessions})
}

func (d *Server) handleEvict(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req daemonclient.EvictRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	d.Evict(req.Profile)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"ok\":true}\n"))
}

func (d *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"ok\":true}\n"))
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	d.Drain()
}

func writeDrainingResponse(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Ccmorph-Draining", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte("{\"error\":\"daemon draining\",\"draining\":true}\n"))
}

func (d *Server) handleLease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	d.mu.Lock()
	draining := d.closed || d.draining
	d.mu.Unlock()
	if draining {
		writeDrainingResponse(w)
		return
	}
	var req daemonclient.LeaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		d.ensureIdleDaemonArmed()
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	role := req.Role
	if role != "session" {
		role = "subagent"
	}
	id, port, err := d.AcquireProfile(req.Profile, req.Model, role, req.LauncherPID)
	if err != nil {
		if errors.Is(err, errDaemonDraining) {
			writeDrainingResponse(w)
			return
		}
		d.ensureIdleDaemonArmed()
		w.Header().Set("Content-Type", "application/x-ndjson")
		var refusal *adapter.RefusalError
		refused := errors.As(err, &refusal) && refusal.Refused
		_ = json.NewEncoder(w).Encode(daemonclient.LeaseResponse{OK: false, Refused: refused, Error: err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	defer d.ReleaseLease(id)
	_ = json.NewEncoder(w).Encode(daemonclient.LeaseResponse{
		OK:         true,
		PID:        os.Getpid(),
		Port:       port,
		Supervised: d.supervised,
	})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	select {
	case <-r.Context().Done():
	case <-d.done:
	}
}

// RunDaemon is the `ccmorph-core daemon` entrypoint auto-spawned by `ccmorph run`
// when no supervised `ccmorph serve` is listening on daemon.sock.
func RunDaemon(args []string) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	stateDir := fs.String("state-dir", paths.ProfileRoot(), "ccmorph state directory")
	profileDirs := fs.String("profile-dirs", "", "ccmorph profiles directory")
	idleSec := fs.Int("idle-seconds", int(defaultAutoDaemonIdle.Seconds()), "exit after idle seconds with zero leases")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	pdirs := *profileDirs
	if pdirs == "" {
		pdirs = filepath.Join(*stateDir, "profiles")
	}
	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "[ccmorph-daemon] "+format+"\n", a...)
	}
	ds := NewServer(*stateDir, pdirs, false, logf)
	if *idleSec > 0 {
		ds.idleDaemon = time.Duration(*idleSec) * time.Second
	}
	if err := ds.StartControl(); err != nil {
		fmt.Fprintf(os.Stderr, "ccmorph-daemon: %v\n", err)
		return 1
	}
	defer ds.Close()

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sig)

	select {
	case <-sig:
	case <-ds.Done():
	}
	return 0
}
