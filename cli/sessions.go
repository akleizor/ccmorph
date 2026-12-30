package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

// sessionRecord is the private metadata written by a ccmorph launcher while a
// Claude Code session is running (<state>/sessions/<relay_id>.json).
type sessionRecord struct {
	RelayID   string   `json:"relay_id"`
	RelayPID  int      `json:"relay_pid"`
	ClaudePID int      `json:"claude_pid"`
	Version   string   `json:"version"`
	Binary    string   `json:"binary,omitempty"`
	Profile   string   `json:"profile"`
	SessionID string   `json:"session_id,omitempty"`
	ConfigDir string   `json:"config_dir,omitempty"`
	CWD       string   `json:"cwd,omitempty"`
	Flags     []string `json:"flags,omitempty"`
	Private   bool     `json:"private"`
	StartedAt int64    `json:"started_at"`
}

// claudeSessionFile is the subset of fields Claude Code writes to
// <CLAUDE_CONFIG_DIR>/sessions/<pid>.json for each interactive session.
type claudeSessionFile struct {
	PID             int    `json:"pid"`
	SessionID       string `json:"sessionId"`
	CWD             string `json:"cwd"`
	StartedAt       int64  `json:"startedAt"`
	Version         string `json:"version"`
	Name            string `json:"name"`
	Status          string `json:"status"`
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
}

// LiveSession is one running interactive Claude Code session owned by a ccmorph
// launcher, emitted by `ccmorph sessions --json`.
type LiveSession struct {
	SessionID string         `json:"session_id"`
	RelayID   string         `json:"relay_id,omitempty"`
	RelayPID  int            `json:"relay_pid"`
	ClaudePID int            `json:"claude_pid"`
	Profile   string         `json:"profile"`
	Version   string         `json:"version,omitempty"`
	Binary    string         `json:"binary,omitempty"`
	Outdated  bool           `json:"outdated"`
	CanReload bool           `json:"can_reload"`
	Private   bool           `json:"private"`
	CWD       string         `json:"cwd,omitempty"`
	Flags     []string       `json:"flags,omitempty"`
	StartedAt int64          `json:"started_at,omitempty"`
	Details   SessionDetails `json:",embed"`
}

// SessionDetails comes from Claude Code's live session metadata.
type SessionDetails struct {
	Name            string `json:"name,omitempty"`
	Status          string `json:"status,omitempty"`
	StatusUpdatedAt int64  `json:"status_updated_at,omitempty"`
	ClaudeVersion   string `json:"claude_version,omitempty"`
}

// DaemonStatus is the single ccmorph daemon's identity as `ccmorph sessions`
// sees it (GH-2209): version and binary identity, and whether it runs older
// code than the on-disk ccmorph (Outdated).
type DaemonStatus struct {
	Running  bool   `json:"running"`
	PID      int    `json:"pid,omitempty"`
	Version  string `json:"version,omitempty"`
	Binary   string `json:"binary,omitempty"`
	Outdated bool   `json:"outdated"`
}

// SessionsReport is the structured payload printed by `ccmorph sessions --json`.
type SessionsReport struct {
	CurrentVersion string        `json:"current_version"`
	CurrentBinary  string        `json:"current_binary,omitempty"`
	Daemon         DaemonStatus  `json:"daemon"`
	Sessions       []LiveSession `json:"sessions"`
}

// Test seams for exec and signal delivery.
var (
	execSyscall     = syscall.Exec
	killProcess     = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }
	resolveExecBin  = defaultResolveExecBin
	currentExecPath = defaultCurrentExecPath
)

func defaultCurrentExecPath() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return exe
}

func defaultResolveExecBin() (string, error) {
	if p, err := exec.LookPath("ccmorph"); err == nil && p != "" {
		return p, nil
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe, nil
	}
	return "", fmt.Errorf("cannot locate ccmorph executable")
}

// liveSessions reads and publishes records for the local relay processes.
type liveSessions struct{ env *runtimeEnv }

func (flow *liveSessions) sessionsDir() string {
	return filepath.Join(flow.env.dir, "sessions")
}

func (flow *liveSessions) sessionRecordPath(relayID string) string {
	return filepath.Join(flow.sessionsDir(), relayID+".json")
}

func (flow *liveSessions) writeSessionRecord(rec sessionRecord) string {
	if rec.RelayID == "" || rec.ClaudePID <= 0 {
		return ""
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return ""
	}
	path := flow.sessionRecordPath(rec.RelayID)
	if err := paths.AtomicWrite(paths.WriteIn{
		Path:  path,
		Temp:  ".session-*.tmp",
		Data:  append(data, '\n'),
		Mode:  0o600,
		Mkdir: 0o700,
	}); err != nil {
		return ""
	}
	return path
}

func readClaudeSessionFile(configDir string, pid int) (claudeSessionFile, bool) {
	if configDir == "" || pid <= 0 {
		return claudeSessionFile{}, false
	}
	path := filepath.Join(configDir, "sessions", strconv.Itoa(pid)+".json")
	raw, err := paths.ReadRegularFile(path)
	if err != nil {
		return claudeSessionFile{}, false
	}
	var cs claudeSessionFile
	if json.Unmarshal(raw, &cs) != nil || cs.PID != pid {
		return claudeSessionFile{}, false
	}
	return cs, true
}

var cellarVersionRe = regexp.MustCompile(`/Cellar/ccmorph/([^/]+)/`)

func versionFromCommand(args string) string {
	if m := cellarVersionRe.FindStringSubmatch(args); len(m) == 2 {
		return m[1]
	}
	return ""
}

func (flow *liveSessions) currentCorePath() string {
	if flow.env.libexec != "" {
		core := filepath.Join(flow.env.libexec, "ccmorph-core")
		if _, err := os.Stat(core); err == nil {
			if real, err := filepath.EvalSymlinks(core); err == nil {
				return real
			}
			return core
		}
	}
	return currentExecPath()
}

func (flow *liveSessions) discoverSessions() (SessionsReport, error) {
	curBin := flow.currentCorePath()
	report := SessionsReport{
		CurrentVersion: flow.env.version,
		CurrentBinary:  curBin,
		Sessions:       []LiveSession{},
	}
	if h, err := probeDaemon(daemonclient.DaemonSocketPath(flow.env.dir)); err == nil {
		report.Daemon = DaemonStatus{
			Running:  true,
			PID:      h.PID,
			Version:  h.Version,
			Binary:   h.Binary,
			Outdated: daemonBinaryOutdated(h, bridge.CurrentCoreIdentity(Version)),
		}
	}
	table := ops.ProcessTable()
	seenClaude := map[int]bool{}

	// Registry records take precedence over legacy session files.
	registered, err := flow.registeredSessions(table, seenClaude, curBin)
	if err != nil {
		return SessionsReport{}, err
	}
	report.Sessions = append(report.Sessions, registered...)
	report.Sessions = flow.appendLegacy(report.Sessions, table, seenClaude)

	sort.Slice(report.Sessions, func(i, j int) bool {
		if report.Sessions[i].StartedAt != report.Sessions[j].StartedAt {
			return report.Sessions[i].StartedAt < report.Sessions[j].StartedAt
		}
		return report.Sessions[i].ClaudePID < report.Sessions[j].ClaudePID
	})
	return report, nil
}

func (flow *liveSessions) registeredSessions(table ops.ProcTable, seenClaude map[int]bool, curBin string) ([]LiveSession, error) {
	dir := flow.sessionsDir()
	f, err := paths.OpenDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var sessions []LiveSession
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		sess, err := flow.readRegistered(filepath.Join(dir, e.Name()), table, curBin)
		if err != nil {
			return nil, err
		}
		if sess.ClaudePID == 0 {
			continue
		}
		seenClaude[sess.ClaudePID] = true
		sessions = append(sessions, sess)
	}
	return sessions, nil
}

func (flow *liveSessions) readRegistered(path string, table ops.ProcTable, curBin string) (LiveSession, error) {
	l := flow.env
	raw, err := paths.ReadRegularFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return LiveSession{}, nil
	}
	if err != nil {
		return LiveSession{}, err
	}
	var rec sessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return LiveSession{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if rec.RelayPID <= 0 || rec.ClaudePID <= 0 {
		return LiveSession{}, fmt.Errorf("invalid session record %s: expected positive relay and Claude PIDs", path)
	}
	if !ops.IsRelayChild(table, rec.RelayPID, rec.ClaudePID) {
		return LiveSession{}, nil
	}
	sess := LiveSession{
		SessionID: rec.SessionID,
		RelayID:   rec.RelayID,
		RelayPID:  rec.RelayPID,
		ClaudePID: rec.ClaudePID,
		Profile:   rec.Profile,
		Version:   rec.Version,
		Binary:    rec.Binary,
		CanReload: true,
		Private:   rec.Private,
		CWD:       rec.CWD,
		Flags:     rec.Flags,
		StartedAt: rec.StartedAt,
	}
	cfgDir := rec.ConfigDir
	if cfgDir == "" && rec.Profile != "" {
		cfgDir = filepath.Join(l.profileDirs, rec.Profile)
	}
	if cs, ok := readClaudeSessionFile(cfgDir, rec.ClaudePID); ok {
		applyClaudeSessionDetails(&sess, cs)
	}
	sess.Outdated = isSessionOutdated(sess.Version, sess.Binary, l.version, curBin, sess.CanReload)
	return sess, nil
}

func applyClaudeSessionDetails(sess *LiveSession, cs claudeSessionFile) {
	if cs.SessionID != "" {
		sess.SessionID = cs.SessionID
	}
	if cs.CWD != "" {
		sess.CWD = cs.CWD
	}
	sess.Details.Name = cs.Name
	sess.Details.Status = cs.Status
	sess.Details.StatusUpdatedAt = cs.StatusUpdatedAt
	sess.Details.ClaudeVersion = cs.Version
	if sess.StartedAt == 0 && cs.StartedAt > 0 {
		sess.StartedAt = cs.StartedAt / 1000
	}
}

type sessionCfgRoot struct {
	profile string
	dir     string
}

func sessionConfigRoots(profileDirs string) []sessionCfgRoot {
	roots := []sessionCfgRoot{{profile: "", dir: paths.ClaudeHome()}}
	if dirs, err := os.ReadDir(profileDirs); err == nil {
		for _, d := range dirs {
			if d.IsDir() {
				roots = append(roots, sessionCfgRoot{
					profile: d.Name(),
					dir:     filepath.Join(profileDirs, d.Name()),
				})
			}
		}
	}
	return roots
}

type legacyDaemonLookup struct {
	dir      string
	fetched  bool
	sessions map[string]string
}

func (d *legacyDaemonLookup) profile(relayPID int) string {
	if !d.fetched {
		d.sessions = daemonclient.DaemonSessions(d.dir)
		d.fetched = true
	}
	return d.sessions[strconv.Itoa(relayPID)]
}

func (flow *liveSessions) appendLegacy(sessions []LiveSession, table ops.ProcTable, seenClaude map[int]bool) []LiveSession {
	l := flow.env
	daemon := &legacyDaemonLookup{dir: l.dir}
	for _, root := range sessionConfigRoots(l.profileDirs) {
		sessions = appendLegacyRootSessions(root, daemon, sessions, table, seenClaude)
	}
	return sessions
}

func appendLegacyRootSessions(root sessionCfgRoot, daemon *legacyDaemonLookup, sessions []LiveSession, table ops.ProcTable, seenClaude map[int]bool) []LiveSession {
	entries, err := os.ReadDir(filepath.Join(root.dir, "sessions"))
	if err != nil {
		return sessions
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil || pid <= 0 || seenClaude[pid] {
			continue
		}
		relayPID, relayArgs := ops.RelayAncestor(table, pid)
		if relayPID <= 0 {
			continue
		}
		cs, ok := readClaudeSessionFile(root.dir, pid)
		if !ok {
			continue
		}
		seenClaude[pid] = true
		prof := root.profile
		if prof == "" {
			prof = daemon.profile(relayPID)
		}
		if prof == "" {
			prof = ops.SessionAdapter(table, relayPID)
		}
		sess := LiveSession{
			SessionID: cs.SessionID,
			RelayPID:  relayPID,
			ClaudePID: pid,
			Profile:   prof,
			Version:   versionFromCommand(relayArgs),
			Outdated:  true,
			CanReload: false,
			Private:   privateViewProfile(root.dir) != "",
			CWD:       cs.CWD,
			Details:   SessionDetails{Name: cs.Name, Status: cs.Status, StatusUpdatedAt: cs.StatusUpdatedAt, ClaudeVersion: cs.Version},
			StartedAt: cs.StartedAt / 1000,
		}
		sessions = append(sessions, sess)
	}
	return sessions
}

func isSessionOutdated(ver, bin, curVer, curBin string, canReload bool) bool {
	if !canReload {
		return true
	}
	if ver != "" && curVer != "" && ver != curVer {
		return true
	}
	if bin != "" && curBin != "" && bin != curBin && !paths.SameFile(bin, curBin) {
		return true
	}
	return false
}

// sessions is `ccmorph sessions [--json]`: atomic read-only query of live
// ccmorph-launched Claude Code sessions.
func (flow *liveSessions) sessions(args []string) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
			continue
		}
		flow.env.err("unknown option '" + a + "'")
		flow.env.err("usage: " + usageLine("sessions"))
		return 2
	}
	report, err := flow.discoverSessions()
	if err != nil {
		flow.env.err("cannot list sessions: " + err.Error())
		return 1
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(report)
		return 0
	}
	flow.printSessions(report)
	return 0
}

func (flow *liveSessions) printSessions(report SessionsReport) {
	if report.Daemon.Running {
		ver := report.Daemon.Version
		if ver == "" {
			ver = "?"
		}
		line := "daemon: v" + ver + " (pid " + strconv.Itoa(report.Daemon.PID) + ")"
		if report.Daemon.Outdated {
			line += " — outdated: the on-disk ccmorph binary is newer"
		}
		fmt.Println(line)
	}
	if len(report.Sessions) == 0 {
		fmt.Println(flow.env.colors.dim + "No running ccmorph sessions." + flow.env.colors.reset)
		return
	}
	for _, s := range report.Sessions {
		prof := s.Profile
		if prof == "" {
			prof = "(none)"
		}
		ver := s.Version
		if ver == "" {
			ver = "?"
		}
		if s.Outdated {
			ver += " (outdated)"
		}
		status := s.Details.Status
		if status == "" {
			status = "unknown"
		}
		label := s.Details.Name
		if label == "" {
			label = paths.SpelledFromHome(s.CWD)
		}
		id := s.SessionID
		if id == "" {
			id = s.RelayID
		}
		fmt.Printf("%-12s %-20s %-8s %s  %s\n", prof, ver, status, id, label)
	}
}

// reload is `ccmorph reload <session-id|relay-id> [--if-idle] [--json]`:
// atomic single-session reload. It never loops over multiple sessions.
func (flow *launchController) reload(args []string) int {
	var target string
	ifIdle := false
	asJSON := false
	for _, a := range args {
		switch a {
		case "--if-idle":
			ifIdle = true
		case "--json":
			asJSON = true
		default:
			if strings.HasPrefix(a, "-") {
				flow.env.err("unknown option '" + a + "'")
				flow.env.err("usage: " + usageLine("reload"))
				return 2
			}
			if target != "" {
				return (profileGuard{env: flow.env}).extraArg("reload", a)
			}
			target = a
		}
	}
	if target == "" {
		flow.env.err("usage: " + usageLine("reload"))
		return 2
	}

	match := (&liveSessions{env: flow.env}).reloadTarget(flow.session.routes, target, ifIdle)
	if match == nil {
		return 1
	}

	signal := "profile=" + match.Profile + "\nsession=" + match.SessionID
	if model, effort, ok := flow.env.history().modelState(match.SessionID); ok {
		if match.Profile == "" || (routeInspector{env: flow.env}).modelKnown(match.Profile, model) != 1 {
			signal += "\nmodel=" + model
		}
		signal += "\neffort=" + effort
	}
	signal += "\nreload=1"

	// Re-verify process ancestry right before writing the relay file and signalling.
	if !ops.IsRelayChild(ops.ProcessTable(), match.RelayPID, match.ClaudePID) {
		flow.env.err("session '" + target + "' ended before reload started")
		return 1
	}
	relayFile := filepath.Join(flow.env.dir, paths.ReswitchPrefix+match.RelayID)
	if atomicWrite(relayFile, signal+"\n") != nil {
		flow.env.log("reload FAILED to write relay session=" + match.SessionID + " relay_id=" + match.RelayID)
		flow.env.err("could not queue reload")
		return 1
	}
	flow.env.log("reload queued profile=" + match.Profile + " session=" + match.SessionID + " relay_id=" + match.RelayID)
	if killProcess(match.ClaudePID, syscall.SIGTERM) != nil {
		os.Remove(relayFile)
		flow.env.err("could not signal Claude Code (pid " + strconv.Itoa(match.ClaudePID) + ")")
		return 1
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(map[string]any{
			"reloaded":   true,
			"session_id": match.SessionID,
			"relay_id":   match.RelayID,
			"profile":    match.Profile,
			"claude_pid": match.ClaudePID,
		})
		return 0
	}
	fmt.Printf("%sReloading%s %s%s%s (%s)\n", flow.env.colors.accent, flow.env.colors.reset, flow.env.colors.bold, match.Profile, flow.env.colors.reset, match.SessionID)
	return 0
}

func (flow *liveSessions) reloadTarget(routes *adapterSession, target string, ifIdle bool) *LiveSession {
	report, err := flow.discoverSessions()
	if err != nil {
		flow.env.err("cannot list sessions: " + err.Error())
		return nil
	}
	match := findLiveSession(report.Sessions, target)
	if match == nil {
		flow.env.err("no live ccmorph session matching '" + target + "'")
		return nil
	}
	if match.Private {
		flow.env.err("cannot reload private session '" + target + "' (conversation is deleted on exit)")
		return nil
	}
	if !match.CanReload || match.RelayID == "" {
		flow.env.err("session '" + target + "' was launched by an older ccmorph binary without in-place reload support; relaunch it manually")
		return nil
	}
	if match.SessionID == "" {
		flow.env.err("session '" + target + "' has no Claude Code session id yet")
		return nil
	}
	if ifIdle && match.Details.Status != "idle" {
		st := match.Details.Status
		if st == "" {
			st = "unknown"
		}
		flow.env.err("session '" + target + "' is not idle (status: " + st + ")")
		return nil
	}
	if match.Profile != "" && !flow.checkReloadProfile(routes, match.Profile) {
		return nil
	}
	return match
}

func findLiveSession(sessions []LiveSession, target string) *LiveSession {
	for i := range sessions {
		s := &sessions[i]
		if (s.SessionID != "" && s.SessionID == target) || (s.RelayID != "" && s.RelayID == target) {
			return s
		}
	}
	return nil
}

func (flow *liveSessions) checkReloadProfile(routes *adapterSession, name string) bool {
	if !profile.ValidName(name) || !flow.env.exists(name) {
		flow.env.err("profile '" + name + "' no longer exists")
		return false
	}
	f, ok := flow.env.profiles.read(name)
	if !ok {
		return false
	}
	return (hopFlow{env: flow.env, routes: routes}).hopCheck(name, f)
}

// execInstalled replaces this launcher process in-place with the currently
// installed `ccmorph` binary so a reload picks up upgrades, plugins, and fresh
// configuration without closing the terminal pane.
func execInstalled(oldLibDir string, next *relayNext) error {
	bin, err := resolveExecBin()
	if err != nil {
		return err
	}
	argv := []string{"ccmorph", "run"}
	if next.profile != "" {
		argv = append(argv, next.profile)
	}
	argv = append(argv, "--")
	argv = append(argv, next.args...)

	env := buildReloadEnv(os.Environ(), oldLibDir)
	return execSyscall(bin, argv, env)
}

func buildReloadEnv(environ []string, oldLibDir string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "_CCMORPH_") {
			continue
		}
		if k == "CCMORPH_LIB_DIR" && (oldLibDir == "" || filepath.Clean(v) == filepath.Clean(oldLibDir)) {
			continue
		}
		if slices.Contains([]string{"CCMORPH_RELAY_ID", "CCMORPH_SET_ENV", "CCMORPH_NOTICE"}, k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func currentTimestamp() int64 { return time.Now().Unix() }
