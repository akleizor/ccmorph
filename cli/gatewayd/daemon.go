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
	"net/url"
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
	"github.com/akleizor/ccmorph/agentproxy"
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

func (d *Server) currentVersion() string {
	v, _, _ := strings.Cut(d.control.binID, "|")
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
	stamp   ConfStamp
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
	stateDir    string
	profileDirs string
	supervised  bool
	logf        func(format string, args ...any)
	startInst   func(adapter.InstanceOptions) (*adapter.Instance, error)

	mu          sync.Mutex
	control     controlState
	pool        profilePool
	binaryCheck binaryVerdict
	routes      *TargetCache
}

const versionProbeBudget = 500 * time.Millisecond

type binaryStamp struct {
	path        string
	mtime, size int64
}

type pendingVersion struct {
	done   chan struct{}
	diskID string
}

// binaryVerdict shares one probe per file stamp and caches the last observed file's identity.
type binaryVerdict struct {
	mu      sync.Mutex
	stamp   binaryStamp
	diskID  string
	pending map[binaryStamp]*pendingVersion
}

func (v *binaryVerdict) check(runningID, path string, probe func(string) string) bool {
	if !bridge.IsCoreIdentityOlder("legacy", runningID) {
		return false
	}
	stamp, diskID, pending := v.lookup(path, probe)
	if stamp.path == "" {
		return false
	}
	if pending != nil {
		timer := time.NewTimer(versionProbeBudget)
		defer timer.Stop()
		select {
		case <-pending.done:
			diskID = pending.diskID
		case <-timer.C:
		}
	}
	if diskID == "" {
		// Never execute the binary again to compute the fallback.
		return bridge.OnDiskBinaryOutdated(runningID, stamp.path, nil)
	}
	return bridge.IsCoreIdentityOlder(runningID, diskID)
}

func (s binaryStamp) identity(version string) string {
	return fmt.Sprintf("%s|%d|ondisk", strings.TrimSpace(version), s.mtime)
}

func (v *binaryVerdict) lookup(path string, probe func(string) string) (binaryStamp, string, *pendingVersion) {
	v.mu.Lock()
	defer v.mu.Unlock()
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return binaryStamp{}, "", nil
	}
	st, err := os.Stat(realPath)
	if err != nil {
		return binaryStamp{}, "", nil
	}
	stamp := binaryStamp{realPath, st.ModTime().UnixNano(), st.Size()}
	if v.stamp != stamp {
		v.stamp, v.diskID = stamp, ""
	}
	if v.diskID != "" || probe == nil {
		return stamp, v.diskID, nil
	}
	pending := v.pending[stamp]
	if pending == nil {
		pending = &pendingVersion{done: make(chan struct{})}
		if v.pending == nil {
			v.pending = make(map[binaryStamp]*pendingVersion)
		}
		v.pending[stamp] = pending
		go v.probe(stamp, pending, probe)
	}
	return stamp, "", pending
}

func (v *binaryVerdict) probe(stamp binaryStamp, pending *pendingVersion, probe func(string) string) {
	diskID := stamp.identity(probe(stamp.path))
	v.mu.Lock()
	defer v.mu.Unlock()
	if bridge.IsCoreIdentityOlder("legacy", diskID) {
		pending.diskID = diskID
		if v.stamp == stamp {
			v.diskID = diskID
		}
	}
	delete(v.pending, stamp)
	close(pending.done)
}

type controlState struct {
	sockPath string
	binID    string
	binPath  string
	proxyEnv string
	// versionProbe asks the executable at a path which release it is.
	// Tests vary the installed release without building two binaries (GH-2209).
	versionProbe    func(string) string
	idleDaemon      time.Duration
	shutdownTimeout time.Duration
	draining        bool
	closed          bool
	evict           evictGate
	sockInfo        os.FileInfo
	ln              net.Listener
	srv             *http.Server
	done            chan struct{}
	closeOnce       sync.Once
}

type profilePool struct {
	idleProfile time.Duration
	profiles    map[string]*daemonProfile
	leases      map[uint64]*activeLease
	nextLease   uint64
}

// ServerConfig configures a gateway daemon. StartInst defaults to adapter.StartInstance.
type ServerConfig struct {
	Core          string // Executable used to start provider bridges.
	CoreVersion   string // Compiled-in release version for core binary identity.
	AnthropicBase *url.URL
	StateDir      string
	ProfileDirs   string
	Supervised    bool
	Logf          func(string, ...any)
	StartInst     func(adapter.InstanceOptions) (*adapter.Instance, error)
	coreID        string
}

// NewServer constructs a daemon Server for cfg.StateDir.
func NewServer(cfg ServerConfig) *Server {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.StartInst == nil {
		cfg.StartInst = adapter.StartInstance
	}
	if cfg.ProfileDirs == "" {
		cfg.ProfileDirs = filepath.Join(cfg.StateDir, "profiles")
	}
	profIdle := defaultAutoProfileIdle
	daemonIdle := defaultAutoDaemonIdle
	if cfg.Supervised {
		profIdle = defaultSupervisedProfileIdle
		daemonIdle = 0
	}
	if cfg.coreID == "" {
		cfg.coreID = daemonCoreID(cfg.CoreVersion)
	}
	binPath, _ := os.Executable()
	d := &Server{
		stateDir:    cfg.StateDir,
		profileDirs: cfg.ProfileDirs,
		supervised:  cfg.Supervised,
		logf:        cfg.Logf,
		startInst:   cfg.StartInst,
		control: controlState{
			sockPath:     daemonclient.DaemonSocketPath(cfg.StateDir),
			binID:        cfg.coreID,
			binPath:      binPath,
			versionProbe: bridge.BinaryFileVersion,
			proxyEnv:     daemonclient.AmbientProxyFingerprint(),
			idleDaemon:   daemonIdle,
			done:         make(chan struct{}),
		},
		pool: profilePool{
			idleProfile: profIdle,
			profiles:    map[string]*daemonProfile{},
			leases:      map[uint64]*activeLease{},
		},
	}
	d.routes = NewTargetCache(TargetCacheConfig{
		StateDir: cfg.StateDir, ProfileDirs: cfg.ProfileDirs, Core: cfg.Core, CoreVersion: cfg.CoreVersion,
		AnthropicBase: cfg.AnthropicBase, Gateway: d.resolveGatewayPick,
	})
	d.routes.onZeroInFlight = d.routesIdle
	return d
}

// acquireControlLock serializes socket probe/drain/unlink/bind across processes
// via DaemonLockPath. When the daemon client spawns an auto-daemon child, it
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
	_, unlock, err := daemonclient.LockStartup(d.stateDir)
	return unlock, err
}

func (d *Server) armIdleDaemonLocked() {
	if d.control.closed || d.control.draining || d.supervised || d.control.idleDaemon <= 0 || !d.emptyLocked() {
		return
	}
	d.control.evict.cancel()
	gen := d.control.evict.gen
	d.control.evict.timer = time.AfterFunc(d.control.idleDaemon, func() {
		d.expireIdleDaemon(gen)
	})
}

func (d *Server) ensureIdleDaemonArmed() {
	d.mu.Lock()
	if d.control.evict.timer == nil {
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
	if err := os.MkdirAll(filepath.Dir(d.control.sockPath), 0o700); err != nil {
		return err
	}
	unlock, err := d.acquireControlLock()
	if err != nil {
		return err
	}
	defer unlock()

	bind, err := d.prepareControlSocket()
	if err != nil || !bind {
		return err
	}
	return d.listenControl()
}

// prepareControlSocket runs under the startup flock. A failed health request
// is not proof that its listener is gone: only a refused Unix dial can leave a
// stale socket to remove. A live daemon must unlink its own socket on drain.
func (d *Server) prepareControlSocket() (bool, error) {
	sock := d.control.sockPath
	info, err := os.Lstat(sock)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return false, fmt.Errorf("control path %s is not a socket", sock)
	}
	h, err := daemonclient.ProbeDaemonHealth(sock)
	if err != nil {
		return true, removeStaleControlSocket(sock, err)
	}
	if h.Supervised {
		if !d.supervised {
			return false, fmt.Errorf("control socket %s is owned by a supervised daemon", sock)
		}
		if h.Binary == d.control.binID {
			return false, nil
		}
	}
	if err := daemonclient.SendDaemonDrain(sock); err != nil {
		return false, fmt.Errorf("drain control socket %s: %w", sock, err)
	}
	daemonclient.WaitSocketGone(sock, 2*time.Second)
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("control socket %s did not go away after drain", sock)
	}
	return true, nil
}

func removeStaleControlSocket(sock string, healthErr error) error {
	var op *net.OpError
	if !errors.As(healthErr, &op) || op.Op != "dial" {
		return fmt.Errorf("probe control socket %s: %w", sock, healthErr)
	}
	if errors.Is(op, os.ErrNotExist) {
		return nil // The owner unlinked it between Lstat and the health probe.
	}
	if !errors.Is(op, syscall.ECONNREFUSED) {
		return fmt.Errorf("probe control socket %s: %w", sock, healthErr)
	}
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale control socket %s: %w", sock, err)
	}
	return nil
}

func (d *Server) listenControl() error {
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: d.control.sockPath, Net: "unix"})
	if err != nil {
		return err
	}
	// Drain unlinks first, then closes. Don't let net unlink a replacement.
	ln.SetUnlinkOnClose(false)
	_ = os.Chmod(d.control.sockPath, 0o600)
	info, err := os.Lstat(d.control.sockPath)
	if err != nil {
		_ = ln.Close()
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", d.handleHealth)
	mux.HandleFunc("/lease", d.handleLease)
	mux.HandleFunc("/sessions", d.handleSessions)
	mux.HandleFunc("/evict", d.handleEvict)
	mux.HandleFunc("/drain", d.handleDrain)

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	d.mu.Lock()
	d.control.ln = ln
	d.control.sockInfo = info
	d.control.srv = srv
	d.mu.Unlock()

	d.writeControlRecords()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.mu.Lock()
			intentional := d.control.draining || d.control.closed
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
		Socket:     d.control.sockPath,
		Binary:     d.control.binID,
		Version:    d.currentVersion(),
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
func (d *Server) Done() <-chan struct{} { return d.control.done }

func (d *Server) unlinkOwnedSocketLocked() {
	if d.control.sockInfo == nil {
		return
	}
	info := d.control.sockInfo
	d.control.sockInfo = nil
	if cur, err := os.Lstat(d.control.sockPath); err == nil && os.SameFile(info, cur) {
		_ = os.Remove(d.control.sockPath)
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
	d.control.closeOnce.Do(func() {
		d.mu.Lock()
		wasDraining := d.control.draining
		empty := d.emptyLocked()
		shutdownTimeout := d.control.shutdownTimeout
		d.control.closed = true
		d.control.draining = true
		d.control.evict.cancel()
		d.unlinkOwnedSocketLocked()
		srv := d.control.srv
		ln := d.control.ln
		d.control.ln = nil
		var insts []*adapter.Instance
		for _, dp := range d.pool.profiles {
			dp.evict.cancel()
			if dp.inst != nil {
				insts = append(insts, dp.inst)
				dp.inst = nil
			}
		}
		d.pool.profiles = map[string]*daemonProfile{}
		d.mu.Unlock()

		close(d.control.done)
		d.routes.Close()
		if srv != nil {
			if shutdownTimeout <= 0 {
				if wasDraining && empty {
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
	})
}

func (d *Server) resolveTarget(pick agentproxy.Pick) (agentproxy.Target, error) {
	t, err := d.routes.Resolve(pick)
	if errors.Is(err, os.ErrNotExist) {
		d.Evict(pick.Word)
	}
	return t, err
}

func (d *Server) statProfileStamp(name string) (ConfStamp, error) {
	stamp, err := statConfStamp(d.stateDir, name)
	if err != nil && profile.ValidName(name) {
		d.Evict(name)
	}
	return stamp, err
}

func profileNeedsRestart(dp *daemonProfile, model string, stamp ConfStamp) bool {
	if dp == nil || dp.stamp != stamp {
		return true
	}
	if dp.err != nil && (dp.model != model || time.Since(dp.at) > FailureKept) {
		return true
	}
	return dp.inst != nil && !dp.inst.Alive()
}

func (d *Server) checkoutProfileLocked(name, model, role string, launcherPID int, stamp ConfStamp) (*daemonProfile, uint64, *adapter.Instance, error) {
	if d.control.closed || d.control.draining {
		return nil, 0, nil, errDaemonDraining
	}
	d.control.evict.cancel()
	var closeOld *adapter.Instance
	dp := d.pool.profiles[name]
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
		d.pool.profiles[name] = dp
	}
	dp.evict.cancel()
	dp.leases++
	d.pool.nextLease++
	id := d.pool.nextLease
	d.pool.leases[id] = &activeLease{
		dp:          dp,
		profile:     name,
		role:        role,
		launcherPID: launcherPID,
	}
	return dp, id, closeOld, nil
}

func (d *Server) ensureProfileStarted(dp *daemonProfile, name, model string) {
	dp.once.Do(func() {
		inst, startErr := d.startInst(adapter.InstanceOptions{
			Profile:     name,
			Model:       model,
			StateDir:    d.stateDir,
			ProfileDirs: d.profileDirs,
			Logf:        d.logf,
		})
		d.mu.Lock()
		if d.control.closed {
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
	closed := d.control.closed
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
	lease, ok := d.pool.leases[id]
	if !ok {
		d.mu.Unlock()
		return
	}
	delete(d.pool.leases, id)
	dp := lease.dp
	if dp != nil {
		dp.leases--
		if dp.leases <= 0 {
			dp.leases = 0
			if dp.evicted {
				toClose = dp.inst
				dp.inst = nil
			} else if d.pool.idleProfile > 0 {
				dp.evict.cancel()
				gen := dp.evict.gen
				name := dp.name
				dp.evict.timer = time.AfterFunc(d.pool.idleProfile, func() {
					d.expireIdleProfile(name, dp, gen)
				})
			}
		}
	}
	shouldClose = d.finishDrainLocked()
	d.armIdleDaemonLocked()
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
	if !d.control.closed && d.pool.profiles[name] == dp && dp.leases == 0 && dp.evict.gen == gen {
		delete(d.pool.profiles, name)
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
	if d.control.closed || d.supervised || d.control.evict.gen != gen {
		d.mu.Unlock()
		return
	}
	d.control.evict.timer = nil
	if !d.emptyLocked() {
		d.mu.Unlock()
		return
	}
	// Recheck once admission is sealed; a route can start between the
	// idle check and sealing. If that happens its release finishes the drain.
	d.control.draining = true
	d.routes.stopAccepting()
	shouldClose := d.finishDrainLocked()
	d.mu.Unlock()
	if shouldClose {
		d.Close()
	}
}

// Evict removes name from the active profile pool, closing its instance immediately
// if idle or as soon as active leases release.
func (d *Server) Evict(name string) {
	var toClose *adapter.Instance
	d.mu.Lock()
	if dp := d.pool.profiles[name]; dp != nil {
		dp.evicted = true
		dp.evict.cancel()
		delete(d.pool.profiles, name)
		if dp.leases == 0 && dp.inst != nil {
			toClose = dp.inst
			dp.inst = nil
		}
	}
	d.mu.Unlock()
	d.routes.Evict(name)
	if toClose != nil {
		toClose.Close()
	}
}

func (d *Server) emptyLocked() bool {
	return len(d.pool.leases) == 0 && d.routes.InFlight() == 0
}

func (d *Server) finishDrainLocked() bool {
	if d.control.closed || !d.control.draining || !d.emptyLocked() {
		return false
	}
	d.control.closed = true
	return true
}

func (d *Server) routesIdle() {
	d.mu.Lock()
	shouldClose := d.finishDrainLocked()
	if d.control.evict.timer == nil {
		d.armIdleDaemonLocked()
	}
	d.mu.Unlock()
	if shouldClose {
		go d.Close()
	}
}

// Drain unlinks the control socket so a newer binary can bind immediately,
// keeping existing leases and routed requests alive until they finish.
func (d *Server) Drain() {
	d.mu.Lock()
	d.control.draining = true
	d.routes.stopAccepting()
	d.control.evict.cancel()
	d.unlinkOwnedSocketLocked()
	ln := d.control.ln
	d.control.ln = nil
	shouldClose := d.finishDrainLocked()
	d.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if shouldClose {
		go d.Close()
	}
}

func (d *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	names := make([]string, 0, len(d.pool.profiles))
	for k := range d.pool.profiles {
		names = append(names, k)
	}
	slices.Sort(names)
	h := daemonclient.DaemonHealth{
		PID:        os.Getpid(),
		Binary:     d.control.binID,
		ProxyEnv:   d.control.proxyEnv,
		Version:    d.currentVersion(),
		Supervised: d.supervised,
		Draining:   d.control.draining,
		Leases:     len(d.pool.leases),
		Profiles:   names,
	}
	path, probe := d.control.binPath, d.control.versionProbe
	d.mu.Unlock()
	// GH-2209: the file at my own path may carry a newer release than the code
	// running (upgrade in place, supervised daemon never restarted). The
	// release is asked of the binary itself — my identity only ever stamps my
	// own version, which would tie every release comparison to mtime.
	h.Outdated = d.binaryCheck.check(h.Binary, path, probe)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h)
}

func (d *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	sessions := map[string]string{}
	for _, l := range d.pool.leases {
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
	draining := d.control.closed || d.control.draining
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
	if role != daemonclient.RoleSession {
		role = daemonclient.RoleSubagent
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
	case <-d.control.done:
	}
}

// RunDaemon is the `ccmorph-core daemon` entrypoint auto-spawned by `ccmorph run`
// when no supervised `ccmorph serve` is listening on daemon.sock.
func RunDaemon(args []string, coreVersion string) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	stateDir := fs.String("state-dir", paths.ProfileRoot(), "ccmorph state directory")
	profileDirs := fs.String("profile-dirs", "", "ccmorph profiles directory")
	idleSec := fs.Int("idle-seconds", int(defaultAutoDaemonIdle.Seconds()), "exit after idle seconds with zero leases")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	logf := func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, "[ccmorph-daemon] "+format+"\n", a...)
	}
	ds := NewServer(ServerConfig{StateDir: *stateDir, ProfileDirs: *profileDirs, CoreVersion: coreVersion, Logf: logf})
	if *idleSec > 0 {
		ds.control.idleDaemon = time.Duration(*idleSec) * time.Second
	}
	if err := ds.StartControl(); err != nil {
		fmt.Fprintf(os.Stderr, "ccmorph-daemon: %v\n", err)
		return 1
	}
	defer ds.Close()

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sig)

	select {
	case <-sig:
	case <-ds.Done():
	}
	return 0
}
