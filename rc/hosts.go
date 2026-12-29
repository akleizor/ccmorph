package rc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/proc"
)

const (
	hostTick          = 2 * time.Second
	hostBackoffMax    = time.Minute
	hostHealthy       = 5 * time.Minute
	hostGrace         = 5 * time.Second // includes the launcher's proxy cleanup
	hostLogAge        = 7 * 24 * time.Hour
	hostSweepInterval = 10 * time.Minute
)

// HostsMain keeps the configured Remote Control folders running until stopped.
func HostsMain(argv []string, coreVersion string, stdout, stderr io.Writer) int {
	args, err := ParseHostsArgs(argv)
	if err != nil {
		return rcArgError(err, stdout, stderr)
	}
	rt, err := nativeRuntime(coreVersion, stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph-rc-hosts:", err)
		return RefusalExitCode
	}
	config := args.Config
	if config == "" {
		config = rt.ConfigPath()
	}
	ctx, stop := signal.NotifyContext(context.Background(), proc.TermSignals()...)
	defer stop()
	tick := time.NewTicker(hostTick)
	defer tick.Stop()
	newHostsSupervisor(rt, config).watch(ctx, tick.C)
	return 0
}

type managedRC struct {
	args                  []string
	log, folder           string
	process               *os.Process
	done                  chan struct{}
	err                   error // written by Wait before it closes done
	started, next, stopAt time.Time
	backoff               time.Duration
	adopted               string // start identity of an edge we did not spawn
	stamp                 FileStamp
}

func (m *managedRC) running() bool {
	if m.process == nil {
		return false
	}
	if m.adopted != "" {
		return defaultProcessMatch().EdgeIdentity(m.process.Pid, m.adopted)
	}
	select {
	case <-m.done:
		return false
	default:
		return true
	}
}

func (m *managedRC) signal(sig os.Signal) {
	if m.running() {
		_ = m.process.Signal(sig)
	}
}

func (m *managedRC) delay(now time.Time) {
	if now.Sub(m.started) >= hostHealthy {
		m.backoff = 0
	}
	m.backoff = min(hostBackoffMax, max(hostTick, 2*m.backoff))
	m.next = now.Add(m.backoff)
}

func (m *managedRC) spawn(core string, now time.Time) error {
	m.started = now
	if err := os.MkdirAll(newLogicalPath(m.log).parent().String(), PrivateDirMode); err != nil {
		return err
	}
	f, err := os.OpenFile(m.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, PrivateFileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(core, m.args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = m.folder, f, f
	if err := cmd.Start(); err != nil {
		return err
	}
	m.process, m.done, m.adopted = cmd.Process, make(chan struct{}), ""
	go func() { m.err = cmd.Wait(); close(m.done) }()
	return nil
}

// IsOurEdge matches an exact launcher invocation, never a PID or a route word
// that happened to appear in another process's arguments.
func IsOurEdge(argv []string, route string) bool {
	if len(argv) < 2 {
		return false
	}
	switch filepath.Base(argv[0]) {
	case "ccmorph-core":
		if argv[1] != "rc" {
			return false
		}
		argv = argv[1:]
	case "ccmorph-rc":
	default:
		return false
	}
	a, err := ParseLauncherArgs(argv[1:])
	return err == nil && a.Edge && !a.Switch && a.unswitch.Unswitch == "" && a.Route == route
}

type hostsSupervisor struct {
	rt              *Runtime
	bridge          string
	reload          *ConfigReloader
	snapshot        ConfigSnapshot
	edges, hosts    map[string]*managedRC
	publish         bool
	sweepAt         time.Time
	asked, baseline string
	baselinePending bool
	applied         Optional[string]
	move            inferenceMove
}

type inferenceMove struct {
	proc        *managedRC
	rehand      string
	applyRetry  managedRC
	rehandRetry map[string]*managedRC
	lastRetried string
	edgePID     int
	edgeStarted string
}

func newHostsSupervisor(rt *Runtime, config string) *hostsSupervisor {
	s := &hostsSupervisor{rt: rt, bridge: newLogicalPath(rt.EdgesRoot()).parent().String(), edges: map[string]*managedRC{}, hosts: map[string]*managedRC{}}
	env := NewEnvSession(rt)
	env.Log = func(msg string) { s.logf("%s", msg) }
	s.reload = NewConfigReloader(config, rt.StateRoot(), env, s.logf)
	s.reload.Now = rt.Now
	if b, err := ReadRecordBytes(newLogicalPath(s.bridge).join("inference-wanted").String(), MaxRecordBytes); err == nil {
		s.applied = Some(strings.TrimSpace(string(b)))
		// Compare the first config load with the last handled request so an
		// inference= removal while stopped goes through the normal edit path.
		s.asked = s.applied.Value
	}
	return s
}

func (s *hostsSupervisor) logf(format string, args ...any) {
	fmt.Fprintf(s.rt.Stderr, "ccmorph-rc-hosts: "+format+"\n", args...)
}

func (s *hostsSupervisor) watch(ctx context.Context, ticks <-chan time.Time) {
	defer s.shutdown()
	s.logf("watching %s", s.reload.ConfigPath)
	for ctx.Err() == nil {
		s.cycle(ctx, s.rt.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

func (s *hostsSupervisor) cycle(ctx context.Context, now time.Time) {
	s.reloadConfig(ctx)
	edgeWant, ready := s.reconcileEdges(now)
	s.reconcileHosts(now, edgeWant, ready)
	s.tendInference(now, ready)
	if s.publish {
		s.publishHosted()
	}
	if !s.sweepAt.After(now) {
		s.sweepLogs(now)
		s.sweepAt = now.Add(hostSweepInterval)
	}
}

func (s *hostsSupervisor) reloadConfig(ctx context.Context) {
	snap, changed, _ := s.reload.Check(ctx)
	if !changed {
		return
	}
	if s.asked != snap.Inference {
		s.baselinePending = s.move.proc != nil && s.move.rehand == ""
		if s.baselinePending {
			s.move.proc.signal(syscall.SIGTERM)
		} else {
			s.baseline = ReadInference(InferencePath(s.bridge))
		}
		s.move.applyRetry = managedRC{}
	}
	s.asked, s.snapshot, s.publish = snap.Inference, snap, true
}

func (s *hostsSupervisor) reconcileEdges(now time.Time) (map[string]*managedRC, map[string]EdgeRecord) {
	edgeWant := make(map[string]*managedRC)
	for _, route := range s.snapshot.Routes {
		if s.snapshot.UnreadableRoutes[route] {
			// Keep a tracked live edge as-is. Leave untracked serving edges
			// alone until there are known pins to validate them against.
			if cur := s.edges[route]; cur != nil && cur.running() {
				edgeWant[route] = cur
			}
			continue
		}
		edgeWant[route] = s.desiredEdge(route)
	}
	s.reconcile(now, s.edges, edgeWant)
	ready := make(map[string]EdgeRecord)
	for route, m := range s.edges {
		if s.snapshot.UnreadableRoutes[route] {
			continue
		}
		live, serves := servingEdge(s.rt.EdgesRoot(), route)
		if m.process == nil && !m.next.After(now) {
			if serves {
				s.adopt(now, m, route, live)
			} else {
				s.begin(now, m)
			}
		}
		if serves && m.running() && m.process.Pid == live.PID.Value && m.stopAt.IsZero() {
			ready[route] = live
		}
	}
	return edgeWant, ready
}

func (s *hostsSupervisor) desiredEdge(route string) *managedRC {
	args := []string{"rc", route, "--edge"}
	for _, tier := range slices.Sorted(maps.Keys(s.snapshot.Tiers[route])) {
		args = append(args, "--tier", tier+"="+s.snapshot.Tiers[route][tier])
	}
	stamp, err := MtimeOf(newLogicalPath(s.rt.StateRoot()).join(route + ".conf").String())
	_, failed := s.reload.failed[route]
	if cur := s.edges[route]; cur != nil && (err != nil || failed) {
		// Do not replace a live edge on the strength of an unread profile edit.
		stamp = cur.stamp
	}
	return &managedRC{
		args:  args,
		log:   newLogicalPath(s.rt.LogRoot()).join("edge-" + agentproxy.EdgeName(route) + ".log").String(),
		stamp: stamp,
	}
}

func (s *hostsSupervisor) reconcileHosts(now time.Time, edgeWant map[string]*managedRC, ready map[string]EdgeRecord) {
	hostWant := make(map[string]*managedRC)
	for folder, spec := range s.snapshot.Hosts {
		if s.snapshot.UnreadableRoutes[spec.Route] {
			if cur := s.hosts[folder]; cur != nil && cur.args[1] == spec.Route {
				hostWant[folder] = cur
			}
			continue
		}
		args := []string{"rc", spec.Route}
		if edge := edgeWant[spec.Route]; edge != nil {
			args = append(args, edge.args[3:]...)
		}
		args = append(args, "--")
		if s.snapshot.Permission != "" && !hasPermissionMode(spec.Args) {
			args = append(args, "--permission-mode", s.snapshot.Permission)
		}
		args = append(args, spec.Args...)
		hostWant[folder] = &managedRC{
			args:   args,
			folder: folder,
			log:    newLogicalPath(s.rt.LogRoot()).join("host-" + agentproxy.EdgeName(folder) + ".log").String(),
		}
	}
	s.reconcile(now, s.hosts, hostWant)
	for _, m := range s.hosts {
		if _, ok := ready[m.args[1]]; ok && m.process == nil && !m.next.After(now) {
			s.begin(now, m)
		}
	}
}

func hasPermissionMode(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return a == "--permission-mode" || strings.HasPrefix(a, "--permission-mode=") })
}

func (s *hostsSupervisor) begin(now time.Time, m *managedRC) {
	if err := m.spawn(s.rt.CorePath, now); err != nil {
		m.delay(now)
		s.logf("start %s (%s): %v", m.args[1], m.folder, err)
	}
}

func (s *hostsSupervisor) reconcile(now time.Time, live, want map[string]*managedRC) {
	for name, m := range live {
		w := want[name]
		changed := w == nil || m.stamp != w.stamp || !slices.Equal(m.args, w.args)
		if !m.stopAt.IsZero() || changed {
			if !m.running() {
				delete(live, name)
			} else if m.stopAt.IsZero() {
				m.signal(syscall.SIGTERM)
				m.stopAt = now.Add(hostGrace)
			} else if !m.stopAt.After(now) {
				m.signal(syscall.SIGKILL)
			}
		} else if m.process != nil && !m.running() {
			m.process = nil
			m.delay(now)
			s.logf("%s exited (%v); restarting after %s", name, m.err, m.backoff)
		}
	}
	for name, w := range want {
		if live[name] == nil {
			live[name] = w
		}
	}
}

func (s *hostsSupervisor) adopt(now time.Time, m *managedRC, route string, edge EdgeRecord) {
	pid := edge.PID.Value
	started, known := agentproxy.ProcStarted(pid)
	pm := defaultProcessMatch()
	_, argv, ok := pm.ImageOf(pid)
	if !ok || !known || !IsOurEdge(argv, route) || !pm.EdgeIdentity(pid, started) {
		m.started = now
		m.delay(now)
		s.logf("cannot adopt %s: process %d is not an identified edge", route, pid)
		return
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	m.process, m.adopted, m.started = p, started, now
	// The legacy port stays fixed. Replace an identified edge whose pins or
	// CA disagree before permitting it to serve any new host.
	expected := make(map[string]string)
	if p, _ := ReadProfile(s.rt.StateRoot(), route); p.Type != "provider" {
		expected = PinnedTiers(envMap(os.Environ()))
	}
	for k, v := range s.snapshot.Tiers[route] {
		expected[k] = modelid.TrimWindowMarker(v)
	}
	if !maps.Equal(expected, edge.Tiers.Value) || !maps.Equal(s.snapshot.ModelMaps[route], edge.ModelMap.Value) || edge.CA.Value != newLogicalPath(s.bridge).join("edge-ca", "ca.pem").String() {
		m.signal(syscall.SIGTERM)
		m.stopAt = now.Add(hostGrace)
	}
}

func (s *hostsSupervisor) collectMove(now time.Time) bool {
	m := s.move.proc
	if m == nil {
		return false
	}
	if m.running() {
		return true
	}
	target := s.move.rehand
	s.move.proc, s.move.rehand = nil, ""
	if m.err != nil {
		s.move.fail(now, target)
		s.logf("inference %s: %v (see %s)", m.args[1], m.err, m.log)
		return false
	}
	if target == "" {
		s.move.applyRetry = managedRC{}
		s.recordAsk(m.args[1])
	} else {
		delete(s.move.rehandRetry, target)
	}
	return false
}

func (m *inferenceMove) fail(now time.Time, target string) {
	retry := &m.applyRetry
	if target != "" {
		if m.rehandRetry == nil {
			m.rehandRetry = make(map[string]*managedRC)
		}
		retry = m.rehandRetry[target]
		if retry == nil {
			retry = &managedRC{}
			m.rehandRetry[target] = retry
		}
	}
	retry.started = now
	retry.delay(now)
}

func (s *hostsSupervisor) applyInferenceTarget(word string, ready map[string]EdgeRecord) string {
	if (!s.applied.Set && s.asked == "" && word != "") || (word != "" && word != s.baseline) {
		s.recordAsk(s.asked) // never overwrite a later manual switch
		return ""
	}
	target := s.asked
	if target == "" {
		target = wordRoute
	}
	if target == wordRoute && word == "" {
		s.recordAsk(s.asked)
		return ""
	}
	if len(ready) == 0 && target != wordRoute && target != wordAccount {
		return ""
	}
	return target
}

func (s *hostsSupervisor) inferenceWords(shared string) []string {
	words := []string{shared}
	sessions := newLogicalPath(s.bridge).join("sessions")
	entries, err := os.ReadDir(sessions.String())
	if err != nil {
		return words
	}
	for _, entry := range entries {
		if entry.IsDir() || ValidateSessionID(entry.Name()) != nil {
			continue
		}
		if word := ReadInference(sessions.join(entry.Name()).String()); word != "" {
			words = append(words, word)
		}
	}
	return words
}

func (s *hostsSupervisor) rehandInferenceTarget(now time.Time, word string, ready map[string]EdgeRecord) string {
	if len(ready) != 1 {
		return ""
	}
	for _, edge := range ready {
		pid := edge.PID.Value
		started, ok := agentproxy.ProcStarted(pid)
		if !ok {
			return ""
		}
		if s.move.edgePID != pid || s.move.edgeStarted != started {
			s.move.edgePID, s.move.edgeStarted = pid, started
			s.move.rehandRetry = nil
			s.move.lastRetried = ""
		}
		return s.unheldInferenceTarget(now, word, pid, started)
	}
	return ""
}

func (s *hostsSupervisor) unheldInferenceTarget(now time.Time, word string, pid int, started string) string {
	lookup := launcherSession{bridge: s.bridge}
	seen := make(map[string]bool)
	var readyFailed []string
	next := 0
	for _, w := range s.inferenceWords(word) {
		for _, profile := range ChainTargets(w) {
			if seen[profile] {
				continue
			}
			seen[profile] = true
			if lookup.heldID(profile, pid, started) != "" || InferenceWord(s.rt.EdgesRoot(), profile, "") != profile {
				continue
			}
			retry := s.move.rehandRetry[profile]
			if retry == nil {
				return profile
			}
			if !retry.next.After(now) {
				readyFailed = append(readyFailed, profile)
			}
			// Advance past the previous pick even while it is in backoff.
			if profile == s.move.lastRetried {
				next = len(readyFailed)
			}
		}
	}
	if len(readyFailed) == 0 {
		return ""
	}
	s.move.lastRetried = readyFailed[next%len(readyFailed)]
	return s.move.lastRetried
}

func (s *hostsSupervisor) tendInference(now time.Time, ready map[string]EdgeRecord) {
	if s.collectMove(now) {
		return
	}
	word := ReadInference(InferencePath(s.bridge))
	if s.baselinePending {
		// The superseded switch may have landed despite TERM. Its result is
		// the new baseline, not a later manual switch or a failure of this edit.
		s.baseline, s.baselinePending = word, false
		s.move.applyRetry = managedRC{}
	}
	applying := !s.applied.Set || s.asked != s.applied.Value
	if applying && !s.move.applyRetry.next.After(now) {
		if target := s.applyInferenceTarget(word, ready); target != "" {
			s.startInferenceMove(now, target, "")
			return
		}
	}
	if target := s.rehandInferenceTarget(now, word, ready); target != "" {
		s.startInferenceMove(now, target, target)
	}
}

func (s *hostsSupervisor) startInferenceMove(now time.Time, target, rehand string) {
	args := []string{"rc", target, "--switch"}
	if rehand != "" {
		args = append(args, "--rehand")
	}
	m := &managedRC{args: args, log: newLogicalPath(s.rt.LogRoot()).join("switch.log").String()}
	if err := m.spawn(s.rt.CorePath, now); err != nil {
		s.move.fail(now, rehand)
		s.logf("start inference switch: %v", err)
		return
	}
	s.move.proc, s.move.rehand = m, rehand
}

func (s *hostsSupervisor) recordAsk(target string) {
	if target != s.asked && !(target == wordRoute && s.asked == "") {
		return
	}
	if err := WriteInference(s.asked, newLogicalPath(s.bridge).join("inference-wanted").String()); err != nil {
		s.logf("record inference: %v", err)
		return
	}
	s.applied = Some(s.asked)
}

func (s *hostsSupervisor) hostedPath() string {
	return newLogicalPath(s.bridge).join("hosted.json").String()
}

func (s *hostsSupervisor) hostedRecord() HostedRecord {
	started, ok := agentproxy.ProcStarted(os.Getpid())
	stamp := Null[string]()
	if ok {
		stamp = Some(started)
	}
	overrides := make(OverrideMap)
	for alias, m := range HostTierMap(s.snapshot.Text, nil) {
		if modelid.IsTier(alias) {
			overrides[alias] = m
		}
	}
	return HostedRecord{Routes: Some(append([]string{}, s.snapshot.Routes...)), Overrides: Some(overrides),
		Supervisor: Some(SupervisorRecord{PID: Some(os.Getpid()), Started: stamp})}
}

func (s *hostsSupervisor) publishHosted() {
	if err := WriteStateRecord(s.hostedPath(), s.hostedRecord(), AtomicWriteOptions{MkdirMode: PrivateDirMode}); err != nil {
		s.logf("publish hosted: %v", err)
		return
	}
	s.publish = false
}

func (s *hostsSupervisor) sweepLogs(now time.Time) {
	keep := make(map[string]bool)
	for _, group := range []map[string]*managedRC{s.hosts, s.edges} {
		for _, m := range group {
			keep[m.log] = true
		}
	}
	if s.move.proc != nil {
		keep[s.move.proc.log] = true
	}
	entries, _ := os.ReadDir(s.rt.LogRoot())
	for _, entry := range entries {
		path := newLogicalPath(s.rt.LogRoot()).join(entry.Name()).String()
		if keep[path] {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > hostLogAge {
			_ = os.Remove(path)
		}
	}
}

func (s *hostsSupervisor) shutdown() {
	var children []*managedRC
	for _, group := range []map[string]*managedRC{s.hosts, s.edges} {
		for _, m := range group {
			if m.adopted == "" && m.running() {
				children = append(children, m)
			}
		}
	}
	if s.move.proc != nil && s.move.proc.running() {
		children = append(children, s.move.proc)
	}
	for _, m := range children {
		m.signal(syscall.SIGTERM)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostGrace)
	defer cancel()
	for _, m := range children {
		select {
		case <-m.done:
		case <-ctx.Done():
			m.signal(syscall.SIGKILL)
		}
	}
	rec, err := ReadStateRecord[HostedRecord](s.hostedPath())
	if err == nil && rec.Supervisor.Value.PID.Value == os.Getpid() {
		if err := os.Remove(s.hostedPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logf("unpublish hosted: %v", err)
		}
	}
}
