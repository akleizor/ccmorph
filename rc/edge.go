package rc

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	// EdgeStartTimeout bounds how long edge startup waits for the proxy's
	// READY line, matching the Python launcher's wait_listening default.
	EdgeStartTimeout = 20 * time.Second
	// EdgePollInterval is how often edge startup re-reads readiness.
	EdgePollInterval = 100 * time.Millisecond
	// edgeDiagnosticTailLimit bounds the stderr/log tail carried in an early
	// exit diagnostic.
	edgeDiagnosticTailLimit = 4096
)

// EdgePort is the shared edge port a route uses when no free port was asked
// for, matching the Python launcher's crc32-based edge_port rule.
func EdgePort(route string) int {
	return 47100 + int(crc32.ChecksumIEEE([]byte(route))%800)
}

// EdgeStartRequest describes one edge proxy startup for a bridge directory.
// RouteEnv is the resolved route environment (including ANTHROPIC_API_KEY and
// ANTHROPIC_BASE_URL); the key reaches the child only through RC_KEY_FILE.
// Env is the adapter environment used to build the proxy environment and
// compute pinned tiers; when nil the process environment is inherited.
type EdgeStartRequest struct {
	Route         string
	RouteEnv      map[string]string
	Upstream      string
	ParentPID     int
	ParentStarted string
	Port          int
	RouteModels   bool
	TierOverrides map[string]string
	Env           map[string]string
	Debug         bool
}

// EdgeSession is the per-invocation edge proxy lifecycle surface. It owns its
// clock, polling, process identity and cleanup seams so tests can drive timeout
// and retirement deterministically without package-level state.
type EdgeSession struct {
	CorePath  string
	BridgeDir string
	EdgesDir  string
	LogRoot   string

	ReadyTimeout time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	Ticker       func(time.Duration) (<-chan time.Time, func())
	Report       func(string)
	Command      func(port int, caDir, legacyCA string) []string
	FreePort     func() (int, error)

	ProcStarted     func(pid int) (string, bool)
	Probe           func(pid int) proc.State
	Signal          func(pid int, sig syscall.Signal) error
	CleanupInterval time.Duration
	CleanupTries    int
	Sleep           func(time.Duration)
}

// EdgeProcess is a started edge proxy whose readiness, CA and key consumption
// were verified. Started is the kernel start token captured for PID and
// persisted in the route's edge record; Stop and startup rollback check it
// before signalling so a reused PID is never treated as this edge.
type EdgeProcess struct {
	PID        int
	Started    string
	Port       int
	CA         string
	Upstream   string
	BridgeDir  string
	EdgesDir   string
	Route      string
	RecordPath string
	RouteEnv   RouteEnv
	Tiers      TierMap
	ModelMap   ModelMap

	cmd       *exec.Cmd
	cleaner   *EdgeCleaner
	keyPath   string
	readyPath string
	exited    chan int
	waitOnce  sync.Once
	waitCode  int
	stopMu    sync.Mutex
	stopped   bool
	stopErr   error
}

// NewEdgeSession creates an EdgeSession bound to rt's resolved core, state,
// edges, log and clock dependencies. A nil Runtime produces an unconfigured
// session suitable for tests that inject fields directly.
func NewEdgeSession(rt *Runtime) *EdgeSession {
	s := &EdgeSession{}
	if rt == nil {
		return s
	}
	s.CorePath = rt.CorePath
	if rt.StateRoot != nil {
		s.BridgeDir = newLogicalPath(rt.StateRoot()).join("profiles", ".rc-bridge").String()
	}
	if rt.EdgesRoot != nil {
		s.EdgesDir = rt.EdgesRoot()
	}
	if rt.LogRoot != nil {
		s.LogRoot = rt.LogRoot()
	}
	if rt.Now != nil {
		s.Now = rt.Now
	}
	if rt.Stderr != nil {
		stderr := rt.Stderr
		s.Report = func(line string) {
			fmt.Fprintln(stderr, line)
		}
	}
	return s
}

func (s *EdgeSession) readyTimeout() time.Duration {
	if s.ReadyTimeout > 0 {
		return s.ReadyTimeout
	}
	return EdgeStartTimeout
}

func (s *EdgeSession) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return EdgePollInterval
}

func (s *EdgeSession) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *EdgeSession) ticker(interval time.Duration) (<-chan time.Time, func()) {
	if s.Ticker != nil {
		return s.Ticker(interval)
	}
	tick := time.NewTicker(interval)
	return tick.C, tick.Stop
}

func (s *EdgeSession) procStarted(pid int) (string, bool) {
	if s.ProcStarted != nil {
		return s.ProcStarted(pid)
	}
	return agentproxy.ProcStarted(pid)
}

func (s *EdgeSession) cleaner() *EdgeCleaner {
	c := NewEdgeCleaner()
	c.ProcStarted = s.ProcStarted
	c.Probe = s.Probe
	c.Signal = s.Signal
	c.PollInterval = s.CleanupInterval
	c.Tries = s.CleanupTries
	c.Sleep = s.Sleep
	return c
}

func edgeBaseEnv(env map[string]string) map[string]string {
	if env != nil {
		return maps.Clone(env)
	}
	out := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			out[key] = value
		}
	}
	return out
}

func freeEdgePort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("rc: free edge port listener has no TCP address")
	}
	return addr.Port, nil
}

// StartEdge starts the edge proxy for req's bridge directory, waits for its
// exact READY line with bounded polling, verifies its CA and route-key
// consumption, and publishes the route's edge record with the PID and kernel
// start token. Any failure retires the spawned child and removes its per-launch
// artifacts without removing a pre-existing route record.
func (s *EdgeSession) StartEdge(req EdgeStartRequest) (*EdgeProcess, error) {
	if s == nil {
		return nil, errors.New("rc: nil edge session")
	}
	if req.RouteEnv == nil {
		req.RouteEnv = map[string]string{}
	}
	key := req.RouteEnv["ANTHROPIC_API_KEY"]
	if key == "" {
		return nil, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("route profile '%s' has no key", req.Route),
		}
	}
	if req.RouteEnv["ANTHROPIC_BASE_URL"] == "" {
		return nil, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("profile '%s' has no endpoint", req.Route),
		}
	}
	upstream := req.Upstream
	if upstream == "" {
		upstream = req.RouteEnv["ANTHROPIC_BASE_URL"]
	}
	bridge := s.BridgeDir
	if bridge == "" {
		return nil, errors.New("rc: empty edge bridge directory")
	}
	if s.Command == nil {
		if s.CorePath == "" {
			return nil, errors.New("rc: empty edge proxy executable path")
		}
		if _, err := os.Stat(s.CorePath); err != nil {
			if os.IsNotExist(err) {
				return nil, &DiagnosticError{
					Program: ProgramLauncher,
					Message: fmt.Sprintf("%s not found: the edge proxy is part of ccmorph-core", s.CorePath),
				}
			}
			return nil, fmt.Errorf("stat edge proxy executable: %w", err)
		}
	}
	parentPID := req.ParentPID
	if parentPID <= 0 {
		parentPID = os.Getpid()
	}
	port := req.Port
	if port < 0 || port > 65535 {
		return nil, fmt.Errorf("rc: invalid edge port %d", port)
	}
	cleaner := s.cleaner()
	if err := os.MkdirAll(bridge, PrivateDirMode); err != nil {
		return nil, fmt.Errorf("create edge bridge directory: %w", err)
	}
	if err := os.Chmod(bridge, PrivateDirMode); err != nil {
		return nil, fmt.Errorf("secure edge bridge directory: %w", err)
	}
	if err := cleaner.SweepOrphans(bridge); err != nil {
		return nil, fmt.Errorf("sweep edge orphans: %w", err)
	}
	caDir := newLogicalPath(bridge).join("edge-ca").String()
	if err := os.MkdirAll(caDir, PrivateDirMode); err != nil {
		return nil, fmt.Errorf("create edge CA directory: %w", err)
	}
	if err := os.Chmod(caDir, PrivateDirMode); err != nil {
		return nil, fmt.Errorf("secure edge CA directory: %w", err)
	}
	if port == 0 {
		freeFn := s.FreePort
		if freeFn == nil {
			freeFn = freeEdgePort
		}
		free, err := freeFn()
		if err != nil {
			return nil, fmt.Errorf("select free edge port: %w", err)
		}
		if free <= 0 || free > 65535 {
			return nil, fmt.Errorf("rc: selected invalid edge port %d", free)
		}
		port = free
	}

	keyFile, err := os.CreateTemp(bridge, fmt.Sprintf("route-key.%d.*", os.Getpid()))
	if err != nil {
		return nil, fmt.Errorf("create edge route key file: %w", err)
	}
	keyPath := keyFile.Name()
	defer os.Remove(keyPath)
	defer keyFile.Close()
	if err := keyFile.Chmod(PrivateFileMode); err != nil {
		return nil, fmt.Errorf("secure edge route key file: %w", err)
	}
	if _, err := keyFile.WriteString(key); err != nil {
		return nil, fmt.Errorf("write edge route key file: %w", err)
	}
	if err := keyFile.Close(); err != nil {
		return nil, fmt.Errorf("close edge route key file: %w", err)
	}

	readyFile, err := os.CreateTemp(bridge, fmt.Sprintf("proxy-ready.%d.*", os.Getpid()))
	if err != nil {
		return nil, fmt.Errorf("create edge readiness file: %w", err)
	}
	readyPath := readyFile.Name()
	defer os.Remove(readyPath)
	defer readyFile.Close()

	baseEnv := edgeBaseEnv(req.Env)
	tiers := EdgeTiers(baseEnv, req.RouteEnv, req.RouteModels, req.TierOverrides)
	modelMap := PinnedModelMap(req.RouteEnv)
	parentStarted := req.ParentStarted
	if parentStarted == "" {
		if token, ok := s.procStarted(parentPID); ok {
			parentStarted = token
		}
	}
	// The proxy receives the adapter environment: caller proxy variables stay,
	// dedicated backend credentials and endpoint variables are stripped so the
	// route key reaches the child only through RC_KEY_FILE.
	proxyEnv := BuildAdapterEnv(baseEnv, profile.BackendEnv)
	proxyEnv["RC_UPSTREAM"] = upstream
	proxyEnv["RC_KEY_FILE"] = keyPath
	proxyEnv["RC_PARENT_PID"] = strconv.Itoa(parentPID)
	proxyEnv["RC_PARENT_STARTED"] = parentStarted
	tiersJSON, err := json.Marshal(tiers)
	if err != nil {
		return nil, fmt.Errorf("encode edge tiers: %w", err)
	}
	proxyEnv["RC_TIERS"] = string(tiersJSON)
	modelMapJSON, err := json.Marshal(modelMap)
	if err != nil {
		return nil, fmt.Errorf("encode edge model map: %w", err)
	}
	proxyEnv["RC_MODEL_MAP"] = string(modelMapJSON)
	proxyEnv["RC_INFERENCE"] = InferencePath(bridge)
	proxyEnv["RC_ROUTE_PROFILE"] = req.Route
	if req.Debug {
		proxyEnv["RC_LOG"] = newLogicalPath(bridge).join("debug.log").String()
	} else {
		delete(proxyEnv, "RC_LOG")
	}

	legacyCA := newLogicalPath(bridge).join("mitm", "mitmproxy-ca.pem").String()
	var argv []string
	if s.Command != nil {
		argv = s.Command(port, caDir, legacyCA)
		if len(argv) == 0 {
			return nil, errors.New("rc: configured edge command is empty")
		}
	} else {
		argv = []string{
			s.CorePath, "edge-proxy",
			"--listen", fmt.Sprintf("127.0.0.1:%d", port),
			"--ca-dir", caDir,
			"--legacy-ca", legacyCA,
		}
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open edge stdin device: %w", err)
	}
	defer devNull.Close()
	tail := &edgeTailWriter{limit: edgeDiagnosticTailLimit}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = envMapToSlice(proxyEnv)
	cmd.Stdin = devNull
	cmd.Stdout = readyFile
	cmd.Stderr = tail
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	startErr := cmd.Start()
	_ = devNull.Close()
	_ = readyFile.Close()
	if startErr != nil {
		return nil, fmt.Errorf("edge proxy start failed: %w", startErr)
	}

	pid := cmd.Process.Pid
	started, ok := s.procStarted(pid)
	if !ok {
		// No waiter owns this child yet, so signalling or reaping it here
		// cannot race with a reused PID. A natural exit (anything but the
		// SIGKILL below) reports the early-exit diagnostic; otherwise stop it
		// and report the missing identity rather than leaving an unidentifiable
		// proxy running.
		_ = cmd.Process.Kill()
		waitErr := cmd.Wait()
		code := adapterExitCode(waitErr)
		if code != -int(syscall.SIGKILL) {
			return nil, edgeExitError(code, tail.Tail(), edgeDebugLogTail(bridge, req.Debug))
		}
		return nil, &DiagnosticError{
			Program: ProgramLauncher,
			Message: fmt.Sprintf("could not read edge start token for pid %d (rc=%d)%s",
				pid, code, edgeTailSuffix("; stderr:\n", tail.Tail())),
		}
	}

	exited := make(chan int, 1)
	go func() {
		exited <- adapterExitCode(cmd.Wait())
	}()
	p := &EdgeProcess{
		PID:       pid,
		Started:   started,
		Port:      port,
		Upstream:  upstream,
		BridgeDir: bridge,
		Route:     req.Route,
		cmd:       cmd,
		cleaner:   cleaner,
		keyPath:   keyPath,
		readyPath: readyPath,
		exited:    exited,
	}
	fail := func(err error) (*EdgeProcess, error) {
		_ = p.retireFailedStart()
		return nil, err
	}

	start := s.now()
	tick, stopTick := s.ticker(s.pollInterval())
	defer stopTick()
	timeout := s.readyTimeout()
	expected := fmt.Sprintf("READY pid=%d port=%d", pid, port)
	checkExited := func() (int, bool) {
		select {
		case code := <-exited:
			return code, true
		default:
			return 0, false
		}
	}
	for {
		if code, done := checkExited(); done {
			return fail(edgeExitError(code, tail.Tail(), edgeDebugLogTail(bridge, req.Debug)))
		}
		lines := edgeWholeLines(readyPath)
		if len(lines) > 0 {
			if edgeLinePresent(lines, expected) {
				break
			}
			return fail(&DiagnosticError{
				Program: ProgramLauncher,
				Message: fmt.Sprintf("proxy said %s, not that it serves port %d",
					edgePythonRepr(lines[0]), port),
			})
		}
		select {
		case code := <-exited:
			return fail(edgeExitError(code, tail.Tail(), edgeDebugLogTail(bridge, req.Debug)))
		case <-tick:
		}
		if s.now().Sub(start) >= timeout {
			return fail(edgeTimeoutError(timeout))
		}
	}

	caPath := newLogicalPath(caDir).join("ca.pem").String()
	if _, err := os.Stat(caPath); err != nil {
		if os.IsNotExist(err) {
			return fail(&DiagnosticError{
				Program: ProgramLauncher,
				Message: fmt.Sprintf("proxy CA not generated at %s", caPath),
			})
		}
		return fail(fmt.Errorf("stat edge CA: %w", err))
	}
	if _, err := os.Lstat(keyPath); err == nil {
		return fail(&DiagnosticError{
			Program: ProgramLauncher,
			Message: "proxy did not consume the route key; refusing to continue",
		})
	} else if !os.IsNotExist(err) {
		return fail(fmt.Errorf("check edge route key consumption: %w", err))
	}

	filtered := make(RouteEnv)
	for key, value := range req.RouteEnv {
		if isAllowedRouteEnvKey(key) {
			filtered[key] = value
		}
	}
	edgesDir := s.EdgesDir
	if edgesDir == "" {
		edgesDir = newLogicalPath(bridge).join("edges").String()
	}
	recordPath := newLogicalPath(edgesDir).join(agentproxy.EdgeName(req.Route) + ".json").String()
	record := EdgeRecord{
		PID:      Some(pid),
		Port:     Some(port),
		CA:       Some(caPath),
		Upstream: Some(upstream),
		Tiers:    Some(TierMap(tiers)),
		ModelMap: Some(ModelMap(modelMap)),
		RouteEnv: Some(filtered),
		Route:    Some(req.Route),
		Started:  Some(started),
	}
	if err := WriteStateRecord(recordPath, record, AtomicWriteOptions{
		Mode:       PrivateFileMode,
		MkdirMode:  PrivateDirMode,
		TempPrefix: "." + filepath.Base(recordPath) + ".",
	}); err != nil {
		return fail(fmt.Errorf("publish edge record: %w", err))
	}
	p.CA = caPath
	p.EdgesDir = edgesDir
	p.RecordPath = recordPath
	p.RouteEnv = filtered
	p.Tiers = TierMap(tiers)
	p.ModelMap = ModelMap(modelMap)
	return p, nil
}

// Wait returns the edge child's exit code, waiting for its process to exit.
func (p *EdgeProcess) Wait() int {
	if p == nil || p.exited == nil {
		return -1
	}
	p.waitOnce.Do(func() {
		p.waitCode = <-p.exited
	})
	return p.waitCode
}

// Stop retires the edge process after verifying its recorded start token, then
// removes its owned bridge artifacts and edge record while preserving records
// replaced by another edge and state owned by other live processes.
func (p *EdgeProcess) Stop() error {
	if p == nil {
		return nil
	}
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	if p.stopped {
		return p.stopErr
	}
	p.stopped = true
	if p.cleaner == nil {
		p.cleaner = NewEdgeCleaner()
	}
	// Prove the edge is gone before removing any artifact it owned: a refused
	// retirement (a reused PID or unreadable identity) leaves the launch files
	// for the identity that owns them.
	if err := p.cleaner.Retire(p.PID, p.Started); err != nil {
		p.stopErr = err
		return err
	}
	if p.keyPath != "" {
		_ = os.Remove(p.keyPath)
	}
	if p.readyPath != "" {
		_ = os.Remove(p.readyPath)
	}
	p.removeOwnedRecord()
	if p.BridgeDir != "" {
		if err := p.cleaner.SweepOrphans(p.BridgeDir); err != nil {
			p.stopErr = err
			return err
		}
	}
	return nil
}

func (p *EdgeProcess) retireFailedStart() error {
	if p.cleaner == nil {
		p.cleaner = NewEdgeCleaner()
	}
	rerr := p.cleaner.Retire(p.PID, p.Started)
	var serr error
	if p.BridgeDir != "" {
		serr = p.cleaner.SweepOrphans(p.BridgeDir)
	}
	return errors.Join(rerr, serr)
}

func (p *EdgeProcess) removeOwnedRecord() {
	if p.RecordPath == "" {
		return
	}
	rec, err := ReadStateRecord[EdgeRecord](p.RecordPath)
	if err != nil {
		return
	}
	pid, ok := rec.PID.Get()
	if !ok || pid != p.PID {
		return
	}
	started, ok := rec.Started.Get()
	if !ok || started != p.Started {
		return
	}
	if route, ok := rec.Route.Get(); ok && route != p.Route {
		return
	}
	_ = os.Remove(p.RecordPath)
}

type edgeTailWriter struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (w *edgeTailWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, data...)
	limit := w.limit
	if limit <= 0 {
		limit = edgeDiagnosticTailLimit
	}
	if len(w.buf) > limit {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-limit:]...)
	}
	return len(data), nil
}

func (w *edgeTailWriter) Tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}

func edgeWholeLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	text := string(data)
	end := strings.LastIndex(text, "\n") + 1
	if end <= 0 {
		return nil
	}
	return pySplitLines(text[:end])
}

func edgeLinePresent(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}

func edgePythonRepr(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func edgeTailSuffix(prefix, tail string) string {
	trimmed := strings.TrimSpace(tail)
	if trimmed == "" {
		return ""
	}
	return prefix + trimmed
}

func edgeExitError(code int, stderrTail, logTail string) error {
	message := fmt.Sprintf("proxy exited during startup (rc=%d)", code)
	message += edgeTailSuffix("; stderr:\n", stderrTail)
	message += edgeTailSuffix("; log:\n", logTail)
	return &DiagnosticError{Program: ProgramLauncher, Message: message}
}

func edgeTimeoutError(timeout time.Duration) error {
	message := fmt.Sprintf("proxy did not start listening within %s", timeout)
	if timeout%time.Second == 0 {
		message = fmt.Sprintf("proxy did not start listening within %ds", int(timeout/time.Second))
	}
	return &DiagnosticError{Program: ProgramLauncher, Message: message}
}

func edgeDebugLogTail(bridge string, debug bool) string {
	if !debug {
		return ""
	}
	path := newLogicalPath(bridge).join("debug.log").String()
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	start := info.Size() - edgeDiagnosticTailLimit
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, edgeDiagnosticTailLimit))
	if err != nil {
		return ""
	}
	return string(data)
}
