package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	defaultSupervisedProfileIdle = 10 * time.Minute
	defaultAutoProfileIdle       = 60 * time.Second
	defaultAutoDaemonIdle        = 30 * time.Second
	daemonStartTimeout           = 15 * time.Second
	maxUnixSockPathLen           = 95 // macOS sun_path is 104 bytes incl. NUL
)

// supervisedRestartGrace is how long ensureDaemonRunning polls for a supervised
// `ccmorph serve` replacement to rebind daemon.sock after an expected restart
// before falling back to auto-spawning an unsupervised daemon.
var supervisedRestartGrace = 2500 * time.Millisecond

type daemonHealth struct {
	PID        int      `json:"pid"`
	Binary     string   `json:"binary"`
	ProxyEnv   string   `json:"proxy_env,omitempty"`
	Version    string   `json:"version"`
	Supervised bool     `json:"supervised"`
	Draining   bool     `json:"draining"`
	Leases     int      `json:"leases"`
	Profiles   []string `json:"profiles"`
}

// ambientProxyFingerprint hashes the process's ambient proxy variables so an
// auto-spawned daemon is replaced when a later launch changes proxy or NO_PROXY
// settings, without ever exposing proxy credentials over /health.
func ambientProxyFingerprint() string {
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

type leaseRequest struct {
	Profile     string `json:"profile"`
	Model       string `json:"model,omitempty"`
	Role        string `json:"role,omitempty"` // "session" | "subagent"
	LauncherPID int    `json:"launcher_pid,omitempty"`
}

type leaseResponse struct {
	OK      bool   `json:"ok"`
	PID     int    `json:"pid,omitempty"`
	Port    string `json:"port,omitempty"`
	Refused bool   `json:"refused,omitempty"`
	Error   string `json:"error,omitempty"`
}

type sessionsResponse struct {
	Sessions map[string]string `json:"sessions"`
}

type evictRequest struct {
	Profile string `json:"profile"`
}

type daemonRecord struct {
	PID        int    `json:"pid"`
	Socket     string `json:"socket"`
	Binary     string `json:"binary"`
	Version    string `json:"version"`
	Supervised bool   `json:"supervised"`
}

func daemonRunDir(stateDir string) string {
	return filepath.Join(stateDir, "run")
}

func daemonRecordPath(stateDir string) string {
	return filepath.Join(daemonRunDir(stateDir), "daemon.json")
}

func daemonLockPath(stateDir string) string {
	return filepath.Join(daemonRunDir(stateDir), "daemon.start.lock")
}

func daemonLogPath(stateDir string) string {
	return filepath.Join(daemonRunDir(stateDir), "daemon.log")
}

func daemonSupervisedPath(stateDir string) string {
	return filepath.Join(daemonRunDir(stateDir), "daemon.supervised")
}

// daemonSocketPath returns a deterministic owner-only Unix socket path for
// stateDir that stays within macOS's 104-byte sun_path bound even inside deep
// test temp directories.
func daemonSocketPath(stateDir string) string {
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

// isScriptFile reports whether path begins with a #! shebang (used to honour
// shell-script test doubles installed in place of libexec/ccmorph-core).
func isScriptFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [2]byte
	n, _ := f.Read(hdr[:])
	return n == 2 && hdr[0] == '#' && hdr[1] == '!'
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

type cachedConfMeta struct {
	stamp        confStamp
	typ          string
	env          []string
	tiers        map[string]string
	defaultModel string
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

// daemonServer is the single in-process gateway daemon for one ccmorph state
// directory. It manages one in-process adapter.Instance (shim + translator) per
// active gateway profile, tracks live session leases over a private Unix socket
// (no route-hold children or flock files), and powers both `ccmorph serve` and
// local `ccmorph run` / subagent launches.
type daemonServer struct {
	stateDir    string
	profileDirs string
	sockPath    string
	binID       string
	proxyEnv    string
	supervised  bool
	idleProfile time.Duration
	idleDaemon  time.Duration
	logf        func(format string, args ...any)

	mu        sync.Mutex
	profiles  map[string]*daemonProfile
	leases    map[uint64]*activeLease
	nextLease uint64
	draining  bool
	closed    bool
	evict     evictGate

	// For profiles resolved by `ccmorph serve` (stamp-cached conf metadata + non-gateway targets).
	confMeta  map[string]*cachedConfMeta
	nonGW     map[string]*target
	bridges   []heldBridge
	sockBound bool
	sockInfo  os.FileInfo
	ln        net.Listener
	srv       *http.Server
	done      chan struct{}
	closeOnce sync.Once
	startInst func(adapter.InstanceOptions) (*adapter.Instance, error)
}

func newDaemonServer(stateDir, profileDirs string, supervised bool, logf func(string, ...any)) *daemonServer {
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
	return &daemonServer{
		stateDir:    stateDir,
		profileDirs: profileDirs,
		sockPath:    daemonSocketPath(stateDir),
		binID:       util.CurrentCoreIdentity(),
		proxyEnv:    ambientProxyFingerprint(),
		supervised:  supervised,
		idleProfile: profIdle,
		idleDaemon:  daemonIdle,
		logf:        logf,
		profiles:    map[string]*daemonProfile{},
		leases:      map[uint64]*activeLease{},
		confMeta:    map[string]*cachedConfMeta{},
		nonGW:       map[string]*target{},
		done:        make(chan struct{}),
		startInst:   adapter.StartInstance,
	}
}

// StartControl binds the daemon's private Unix control socket. When supervised
// (`ccmorph serve`) and another healthy supervised daemon with the same binary
// already owns the socket, StartControl returns nil without clobbering it so
// multiple `ccmorph serve` instances on one state dir coexist cleanly.
func (d *daemonServer) StartControl() error {
	if err := os.MkdirAll(daemonRunDir(d.stateDir), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.sockPath), 0o700); err != nil {
		return err
	}
	if h, err := probeDaemonHealth(d.sockPath); err == nil {
		if d.supervised && h.Supervised && h.Binary == d.binID {
			return nil
		}
		if !h.Supervised || h.Binary != d.binID {
			_ = sendDaemonDrain(d.sockPath)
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
	_ = os.Chmod(d.sockPath, 0o600)
	info, _ := os.Stat(d.sockPath)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", d.handleHealth)
	mux.HandleFunc("/lease", d.handleLease)
	mux.HandleFunc("/sessions", d.handleSessions)
	mux.HandleFunc("/evict", d.handleEvict)
	mux.HandleFunc("/drain", d.handleDrain)

	d.mu.Lock()
	d.ln = ln
	d.sockInfo = info
	d.sockBound = true
	d.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	d.mu.Unlock()

	rec, _ := json.Marshal(daemonRecord{
		PID:        os.Getpid(),
		Socket:     d.sockPath,
		Binary:     d.binID,
		Version:    Version,
		Supervised: d.supervised,
	})
	_ = paths.AtomicWrite(paths.WriteIn{
		Path: daemonRecordPath(d.stateDir),
		Temp: ".daemon-",
		Data: append(rec, '\n'),
		Mode: 0o600,
	})
	if d.supervised {
		_ = paths.AtomicWrite(paths.WriteIn{
			Path: daemonSupervisedPath(d.stateDir),
			Temp: ".daemon-sup-",
			Data: []byte(strconv.Itoa(os.Getpid()) + "\n"),
			Mode: 0o600,
		})
	} else {
		_ = os.Remove(daemonSupervisedPath(d.stateDir))
	}

	go func() {
		_ = d.srv.Serve(ln)
	}()
	return nil
}

// Done is closed when the daemon shuts down (idle exit, drain completion, or Close).
func (d *daemonServer) Done() <-chan struct{} { return d.done }

func (d *daemonServer) unlinkOwnedSocketLocked() {
	if !d.sockBound {
		return
	}
	d.sockBound = false
	if d.sockInfo != nil {
		if cur, err := os.Stat(d.sockPath); err == nil && os.SameFile(d.sockInfo, cur) {
			_ = os.Remove(d.sockPath)
		}
	}
	if raw, err := os.ReadFile(daemonRecordPath(d.stateDir)); err == nil {
		var rec daemonRecord
		if json.Unmarshal(raw, &rec) == nil && rec.PID == os.Getpid() {
			_ = os.Remove(daemonRecordPath(d.stateDir))
		}
	}
}

// Close shuts down the control socket, all in-process profile instances, and
// any provider bridges held by this daemon.
func (d *daemonServer) Close() {
	d.closeOnce.Do(func() {
		d.mu.Lock()
		d.closed = true
		d.evict.cancel()
		d.unlinkOwnedSocketLocked()
		srv := d.srv
		ln := d.ln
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
		d.nonGW = map[string]*target{}
		d.mu.Unlock()

		close(d.done)
		if srv != nil {
			_ = srv.Close()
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

func (d *daemonServer) acquireProfile(name, model, role string, launcherPID int) (uint64, string, error) {
	if !profile.ValidName(name) {
		return 0, "", fmt.Errorf("invalid profile name %q", name)
	}
	confPath := filepath.Join(d.stateDir, name+".conf")
	st, err := os.Stat(confPath)
	if err != nil {
		d.Evict(name)
		if errors.Is(err, os.ErrNotExist) {
			return 0, "", fmt.Errorf("profile %q: %w", name, os.ErrNotExist)
		}
		return 0, "", err
	}
	stamp := confStamp{mtime: st.ModTime().UnixNano(), size: st.Size()}

	var closeOld *adapter.Instance
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return 0, "", errors.New("daemon closed")
	}
	d.evict.cancel()
	dp := d.profiles[name]
	if dp == nil || dp.stamp != stamp || (dp.err != nil && (dp.model != model || time.Since(dp.at) > failureKept)) || (dp.inst != nil && !dp.inst.Alive()) {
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
	d.mu.Unlock()

	if closeOld != nil {
		closeOld.Close()
	}

	dp.once.Do(func() {
		inst, startErr := d.startInst(adapter.InstanceOptions{
			Profile:     name,
			Model:       model,
			StateDir:    d.stateDir,
			ProfileDirs: d.profileDirs,
			Logf:        d.logf,
		})
		d.mu.Lock()
		dp.inst, dp.err, dp.at = inst, startErr, time.Now()
		d.mu.Unlock()
	})

	d.mu.Lock()
	inst, startErr := dp.inst, dp.err
	d.mu.Unlock()
	if startErr != nil {
		d.releaseLease(id)
		return 0, "", startErr
	}
	if inst == nil || inst.Port <= 0 {
		d.releaseLease(id)
		return 0, "", fmt.Errorf("adapter for %s named no port", name)
	}
	return id, strconv.Itoa(inst.Port), nil
}

func (d *daemonServer) releaseLease(id uint64) {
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
			shouldClose = true
		} else if !d.supervised && d.idleDaemon > 0 {
			d.evict.cancel()
			gen := d.evict.gen
			d.evict.timer = time.AfterFunc(d.idleDaemon, func() {
				d.expireIdleDaemon(gen)
			})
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

func (d *daemonServer) expireIdleProfile(name string, dp *daemonProfile, gen uint64) {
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

func (d *daemonServer) expireIdleDaemon(gen uint64) {
	d.mu.Lock()
	shouldClose := !d.closed && !d.supervised && len(d.leases) == 0 && d.evict.gen == gen
	d.mu.Unlock()
	if shouldClose {
		d.Close()
	}
}

// Evict removes name from the active profile pool, closing its instance immediately
// if idle or as soon as active leases release.
func (d *daemonServer) Evict(name string) {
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
func (d *daemonServer) Drain() {
	d.mu.Lock()
	d.draining = true
	d.unlinkOwnedSocketLocked()
	ln := d.ln
	d.ln = nil
	empty := len(d.leases) == 0
	d.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if empty {
		go d.Close()
	}
}

func (d *daemonServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	names := make([]string, 0, len(d.profiles))
	for k := range d.profiles {
		names = append(names, k)
	}
	slices.Sort(names)
	h := daemonHealth{
		PID:        os.Getpid(),
		Binary:     d.binID,
		ProxyEnv:   d.proxyEnv,
		Version:    Version,
		Supervised: d.supervised,
		Draining:   d.draining,
		Leases:     len(d.leases),
		Profiles:   names,
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h)
}

func (d *daemonServer) handleSessions(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	sessions := map[string]string{}
	for _, l := range d.leases {
		if l.role == "session" && l.launcherPID > 0 {
			sessions[strconv.Itoa(l.launcherPID)] = l.profile
		}
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sessionsResponse{Sessions: sessions})
}

func (d *daemonServer) handleEvict(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req evictRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	d.Evict(req.Profile)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{\"ok\":true}\n"))
}

func (d *daemonServer) handleDrain(w http.ResponseWriter, r *http.Request) {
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

func (d *daemonServer) handleLease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req leaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Profile == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	role := req.Role
	if role != "session" {
		role = "subagent"
	}
	id, port, err := d.acquireProfile(req.Profile, req.Model, role, req.LauncherPID)
	w.Header().Set("Content-Type", "application/x-ndjson")
	if err != nil {
		var refusal *adapter.RefusalError
		refused := errors.As(err, &refusal) && refusal.Refused
		_ = json.NewEncoder(w).Encode(leaseResponse{OK: false, Refused: refused, Error: err.Error()})
		return
	}
	defer d.releaseLease(id)
	_ = json.NewEncoder(w).Encode(leaseResponse{OK: true, PID: os.Getpid(), Port: port})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	select {
	case <-r.Context().Done():
	case <-d.done:
	}
}

// gatewayResolver returns the agentproxy.GatewayOptions.Resolve function for
// `ccmorph serve`. Gateway apikey profiles resolve directly to in-process
// adapter.Instances owned by d (zero child adapter/translator/tether/route-hold).
func (d *daemonServer) gatewayResolver(l *launcher) func(agentproxy.Pick) (agentproxy.Target, error) {
	dir, profiles := d.stateDir, d.profileDirs
	core := filepath.Join(l.libexec, "ccmorph-core")
	logPath := l.logOrNull()

	return func(pick agentproxy.Pick) (agentproxy.Target, error) {
		confPath := filepath.Join(dir, pick.Word+".conf")
		st, statErr := os.Stat(confPath)
		if statErr != nil {
			d.Evict(pick.Word)
			if errors.Is(statErr, os.ErrNotExist) {
				return agentproxy.Target{}, fmt.Errorf("profile %q: %w", pick.Word, os.ErrNotExist)
			}
			return agentproxy.Target{}, statErr
		}
		stamp := confStamp{mtime: st.ModTime().UnixNano(), size: st.Size()}
		d.mu.Lock()
		meta := d.confMeta[pick.Word]
		d.mu.Unlock()
		if meta == nil || meta.stamp != stamp {
			typ, env, err := util.ProfileEnv(dir, profiles, pick.Word, func(string) {})
			if err != nil {
				return agentproxy.Target{}, err
			}
			tiers := map[string]string{}
			for _, tier := range modelid.TierWords {
				if v, ok := envGet(env, modelid.TierEnvKey(tier)); ok && v != "" {
					tiers[tier] = v
				}
			}
			defaultModel, _ := envGet(env, "ANTHROPIC_MODEL")
			if defaultModel == "" {
				if f, err := profile.Read(dir, pick.Word, false, profile.Defaults(), func(string) {}); err == nil {
					defaultModel = f["model"]
				}
			}
			meta = &cachedConfMeta{
				stamp:        stamp,
				typ:          typ,
				env:          env,
				tiers:        tiers,
				defaultModel: modelid.TrimWindowMarker(defaultModel),
			}
			d.mu.Lock()
			d.confMeta[pick.Word] = meta
			d.mu.Unlock()
		}

		typ, env := meta.typ, meta.env
		if !agentProxyServes(typ) {
			return agentproxy.Target{}, errNotServed
		}
		t := agentproxy.Target{
			Base:         anthropicURL,
			Tiers:        make(map[string]string, len(meta.tiers)),
			DefaultModel: meta.defaultModel,
		}
		for k, v := range meta.tiers {
			t.Tiers[k] = v
		}

		var err error
		if typ == "apikey" || typ == "proxy" {
			t.Key, _ = envGet(env, "ANTHROPIC_API_KEY")
			base, _ := envGet(env, "ANTHROPIC_BASE_URL")
			b, native := nativeBase(base)
			if t.Base, err = url.Parse(b); err != nil || t.Base.Host == "" {
				return agentproxy.Target{}, fmt.Errorf("profile %s has no usable base URL", pick.Word)
			}
			if native {
				return t, nil
			}
			hint := agentproxy.Pick{Word: pick.Word, Model: pick.Model}
			adapterModel, _ := t.Spec().AdapterModel(hint)
			if modelid.IsTier(adapterModel) {
				hint.Model = ""
				adapterModel, _ = t.Spec().AdapterModel(hint)
				if modelid.IsTier(adapterModel) {
					adapterModel = ""
				}
			}
			leaseID, port, err := d.acquireProfile(pick.Word, adapterModel, "subagent", 0)
			if err != nil {
				return agentproxy.Target{}, err
			}
			t.Base = &url.URL{Scheme: "http", Host: "127.0.0.1:" + port}
			if _, err := t.Spec().AdapterModel(pick); err != nil {
				d.releaseLease(leaseID)
				return agentproxy.Target{}, err
			}
			var once sync.Once
			t.Release = func() { once.Do(func() { d.releaseLease(leaseID) }) }
			return t, nil
		}

		// Non-gateway profiles (sub, token, provider): cached per confStamp.
		var deadBridge heldBridge
		d.mu.Lock()
		e := d.nonGW[pick.Word]
		if e == nil || e.stamp != stamp || (e.err != nil && time.Since(e.at) > failureKept) || (e.sub && time.Since(e.at) > subTokenKept) || bridgeGone(e.sb) {
			if e != nil && e.sb != nil {
				deadBridge = heldBridge{b: e.sb, auth: e.sbAuth}
				d.bridges = slices.DeleteFunc(d.bridges, func(hb heldBridge) bool { return hb.b == e.sb })
			}
			e = &target{stamp: stamp}
			d.nonGW[pick.Word] = e
		}
		d.mu.Unlock()
		if deadBridge.b != nil {
			deadBridge.b.Release(deadBridge.auth)
		}

		e.once.Do(func() {
			var res agentproxy.Target
			var sb *util.SharedBridge
			var sbAuth string
			var rerr error
			res = t
			switch typ {
			case "sub":
				tok, err := subToken(filepath.Join(profiles, pick.Word), quota.SubscriptionToken, l.claudeAuthCtx)
				if err != nil {
					rerr = err
				} else {
					res.OAuth = tok
				}
			case "token":
				if res.OAuth, _ = envGet(env, "CLAUDE_CODE_OAUTH_TOKEN"); res.OAuth == "" {
					rerr = errors.New("no OAuth token")
				}
			case "provider":
				b, err := acquireBridge(dir, filepath.Dir(core), logPath, pick.Word, io.Discard)
				if err != nil {
					rerr = err
				} else {
					auth := filepath.Join(dir, "auth", pick.Word)
					d.mu.Lock()
					d.bridges = append(d.bridges, heldBridge{b: b, auth: auth})
					d.mu.Unlock()
					sb, sbAuth = b, auth
					res.Base, res.Key = &url.URL{Scheme: "http", Host: "127.0.0.1:" + b.Port}, b.Key
				}
			default:
				rerr = fmt.Errorf("unsupported profile type %q", typ)
			}
			d.mu.Lock()
			e.t, e.err, e.at, e.sub, e.sb, e.sbAuth = res, rerr, time.Now(), res.OAuth != "", sb, sbAuth
			d.mu.Unlock()
		})

		d.mu.Lock()
		res, rerr := e.t, e.err
		d.mu.Unlock()
		return res, rerr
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
	ds := newDaemonServer(*stateDir, pdirs, false, logf)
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

// ---- Client helpers (used by `ccmorph run`, `agentHop`, `hop`, `sessions`, `rm`/`mv`) ----

type daemonLease struct {
	PID     int
	Port    string
	Native  bool
	Refused bool
	Log     string

	daemon  bool
	lost    <-chan struct{}
	closeFn func()
	once    sync.Once
}

// Dead reports whether the daemon or process holding this lease is gone. For a
// daemon.sock lease, EOF on the open /lease stream signals shutdown or restart
// immediately (even before OS PID reaping or in-process restarts).
func (l *daemonLease) Dead() bool {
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

func (l *daemonLease) Close() {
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

func probeDaemonHealth(sockPath string) (daemonHealth, error) {
	var h daemonHealth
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

func sendDaemonDrain(sockPath string) error {
	cl, tr := unixClient(sockPath, 2*time.Second)
	defer tr.CloseIdleConnections()
	resp, err := cl.Post("http://daemon/drain", "application/json", nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func daemonSessionProfile(stateDir string, launcherPID int) string {
	if stateDir == "" || launcherPID <= 0 {
		return ""
	}
	sockPath := daemonSocketPath(stateDir)
	cl, tr := unixClient(sockPath, 500*time.Millisecond)
	defer tr.CloseIdleConnections()
	resp, err := cl.Get("http://daemon/sessions")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var out sessionsResponse
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return ""
	}
	return out.Sessions[strconv.Itoa(launcherPID)]
}

func daemonEvictProfile(stateDir, name string) {
	if stateDir == "" || name == "" {
		return
	}
	sockPath := daemonSocketPath(stateDir)
	body, _ := json.Marshal(evictRequest{Profile: name})
	cl, tr := unixClient(sockPath, 1*time.Second)
	defer tr.CloseIdleConnections()
	resp, err := cl.Post("http://daemon/evict", "application/json", bytes.NewReader(body))
	if err != nil {
		return
	}
	resp.Body.Close()
}

func ensureDaemonRunning(core, stateDir, profileDirs string) (string, error) {
	sockPath := daemonSocketPath(stateDir)
	wantBin := util.CurrentCoreIdentity()
	if core != "" {
		wantBin = util.BinaryIdentity(core)
	}
	wantProxy := ambientProxyFingerprint()
	reusable := func(h daemonHealth) bool {
		return h.Supervised || (h.Binary == wantBin && h.ProxyEnv == wantProxy)
	}
	if h, err := probeDaemonHealth(sockPath); err == nil && !h.Draining {
		if reusable(h) {
			return sockPath, nil
		}
	}

	if err := os.MkdirAll(daemonRunDir(stateDir), 0o700); err != nil {
		return "", err
	}
	lockPath := daemonLockPath(stateDir)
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
	sawDraining := false
	if h, err := probeDaemonHealth(sockPath); err == nil {
		if !h.Draining {
			if reusable(h) {
				return sockPath, nil
			}
			// Auto-spawned daemon running an older binary or stale ambient proxy
			// environment: drain it so existing sessions finish cleanly while our
			// new daemon takes daemon.sock.
			_ = sendDaemonDrain(sockPath)
			dl := time.Now().Add(2 * time.Second)
			for time.Now().Before(dl) {
				if _, err := os.Stat(sockPath); os.IsNotExist(err) {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
		} else {
			sawDraining = true
		}
	}

	// If a supervised `ccmorph serve` previously owned daemon.sock (or a daemon
	// is mid-drain), wait briefly for the supervisor (launchd/systemd) to bring
	// the replacement online before spawning a competing unsupervised daemon.
	supPath := daemonSupervisedPath(stateDir)
	if (paths.Exists(supPath) || sawDraining) && supervisedRestartGrace > 0 {
		dl := time.Now().Add(supervisedRestartGrace)
		for time.Now().Before(dl) {
			if h, err := probeDaemonHealth(sockPath); err == nil && !h.Draining && reusable(h) {
				return sockPath, nil
			}
			time.Sleep(40 * time.Millisecond)
		}
		_ = os.Remove(supPath)
	}

	logPath := daemonLogPath(stateDir)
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
			var h daemonHealth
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

// acquireAdapterLease acquires a gateway route lease from the single daemon,
// falling back to a private per-launch adapter only when core is a `#!` script
// test double.
func acquireAdapterLease(core, stateDir, profileDirs, profileName, model, role string, launcherPID int, errw io.Writer) (*daemonLease, bool) {
	if isScriptFile(core) {
		_ = os.MkdirAll(daemonRunDir(stateDir), 0o700)
		logPath := daemonLogPath(stateDir)
		pid, port, native, refused, stop, ok := util.PrivateAdapter(core, profileName, model, launcherPID, logPath, errw)
		return &daemonLease{PID: pid, Port: port, Native: native, Refused: refused, Log: logPath, closeFn: stop}, ok
	}
	return acquireDaemonLease(core, stateDir, profileDirs, profileName, model, role, launcherPID, errw)
}

func acquireDaemonLease(core, stateDir, profileDirs, profileName, model, role string, launcherPID int, errw io.Writer) (*daemonLease, bool) {
	if errw == nil {
		errw = io.Discard
	}
	logPath := daemonLogPath(stateDir)
	bare := modelid.TrimWindowMarker(model)
	payload, _ := json.Marshal(leaseRequest{
		Profile:     profileName,
		Model:       bare,
		Role:        role,
		LauncherPID: launcherPID,
	})
	var lastErr string
	const maxAttempts = 5
	retryWait := 50 * time.Millisecond
	for attempt := range maxAttempts {
		sockPath, err := ensureDaemonRunning(core, stateDir, profileDirs)
		if err != nil {
			fmt.Fprintf(errw, "ccmorph: '%s': %v\n", profileName, err)
			return &daemonLease{Log: logPath}, false
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
			DisableKeepAlives:     true,
			ResponseHeaderTimeout: util.AdapterReadyLimit(),
		}
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon/lease", bytes.NewReader(payload))
		if err != nil {
			cancel()
			tr.CloseIdleConnections()
			fmt.Fprintf(errw, "ccmorph: '%s': daemon lease request failed: %v\n", profileName, err)
			return &daemonLease{Log: logPath}, false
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
			return &daemonLease{Log: logPath}, false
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
			return &daemonLease{Log: logPath}, false
		}
		var lr leaseResponse
		if err := json.Unmarshal(line, &lr); err != nil {
			cancel()
			resp.Body.Close()
			tr.CloseIdleConnections()
			fmt.Fprintf(errw, "ccmorph: '%s': invalid daemon response: %v\n", profileName, err)
			return &daemonLease{Log: logPath}, false
		}
		if !lr.OK {
			cancel()
			resp.Body.Close()
			tr.CloseIdleConnections()
			if lr.Error != "" {
				fmt.Fprintln(errw, "ccmorph: "+lr.Error)
			} else {
				fmt.Fprintf(errw, "ccmorph: '%s': adapter did not start.\n", profileName)
			}
			return &daemonLease{Refused: lr.Refused, Log: logPath}, false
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
		return &daemonLease{
			PID:    lr.PID,
			Port:   lr.Port,
			Log:    logPath,
			daemon: true,
			lost:   lost,
			closeFn: func() {
				cancel()
				<-lost
			},
		}, true
	}
	fmt.Fprintln(errw, lastErr)
	return &daemonLease{Log: logPath}, false
}
