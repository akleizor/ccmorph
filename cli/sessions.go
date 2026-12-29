package cli

import (
	"bytes"
	"encoding/json"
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
	Details   SessionDetails `json:"-"`
}

// SessionDetails comes from Claude Code's live session metadata.
type SessionDetails struct {
	Name            string `json:"name,omitempty"`
	Status          string `json:"status,omitempty"`
	StatusUpdatedAt int64  `json:"status_updated_at,omitempty"`
	ClaudeVersion   string `json:"claude_version,omitempty"`
}

// Keep the CLI JSON flat even though Claude's metadata is grouped in Go.
type liveSessionFields LiveSession

type liveSessionJSON struct {
	*liveSessionFields
	SessionDetails
}

func (s LiveSession) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// Let the outer encoder decide whether to escape HTML.
	enc.SetEscapeHTML(false)
	err := enc.Encode(liveSessionJSON{liveSessionFields: (*liveSessionFields)(&s), SessionDetails: s.Details})
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), err
}

func (s *LiveSession) UnmarshalJSON(data []byte) error {
	wire := liveSessionJSON{liveSessionFields: (*liveSessionFields)(s), SessionDetails: s.Details}
	err := json.Unmarshal(data, &wire)
	s.Details = wire.SessionDetails
	return err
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
	killProcess     = syscall.Kill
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

func (flow *verbCLI) sessionsDir() string {
	return filepath.Join(flow.env.dir, "sessions")
}

func (flow *verbCLI) sessionRecordPath(relayID string) string {
	return filepath.Join(flow.sessionsDir(), relayID+".json")
}

func (flow *verbCLI) writeSessionRecord(rec sessionRecord) string {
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
	raw, err := os.ReadFile(path)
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

func (flow *verbCLI) currentCorePath() string {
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

func (flow *verbCLI) discoverSessions() SessionsReport {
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
	report.Sessions = appendRegisteredSessions(flow.env, report.Sessions, table, seenClaude, curBin)
	report.Sessions = appendLegacySessions(flow.env, report.Sessions, table, seenClaude)

	sort.Slice(report.Sessions, func(i, j int) bool {
		if report.Sessions[i].StartedAt != report.Sessions[j].StartedAt {
			return report.Sessions[i].StartedAt < report.Sessions[j].StartedAt
		}
		return report.Sessions[i].ClaudePID < report.Sessions[j].ClaudePID
	})
	return report
}

func appendRegisteredSessions(l *runtimeEnv, sessions []LiveSession, table ops.ProcTable, seenClaude map[int]bool, curBin string) []LiveSession {
	dir := (&verbCLI{env: l}).sessionsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return sessions
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		sess, ok := readRegisteredSession(l, filepath.Join(dir, e.Name()), table, curBin)
		if !ok {
			continue
		}
		seenClaude[sess.ClaudePID] = true
		sessions = append(sessions, sess)
	}
	return sessions
}

func readRegisteredSession(l *runtimeEnv, path string, table ops.ProcTable, curBin string) (LiveSession, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return LiveSession{}, false
	}
	var rec sessionRecord
	if json.Unmarshal(raw, &rec) != nil || rec.RelayPID <= 0 || rec.ClaudePID <= 0 {
		return LiveSession{}, false
	}
	if !ops.IsRelayChild(table, rec.RelayPID, rec.ClaudePID) {
		return LiveSession{}, false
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
	return sess, true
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

func appendLegacySessions(l *runtimeEnv, sessions []LiveSession, table ops.ProcTable, seenClaude map[int]bool) []LiveSession {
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
func (flow *verbCLI) sessions(args []string) int {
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
	report := flow.discoverSessions()
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(report)
		return 0
	}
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
		return 0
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
	return 0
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
				return extraArg(flow.env, "reload", a)
			}
			target = a
		}
	}
	if target == "" {
		flow.env.err("usage: " + usageLine("reload"))
		return 2
	}

	match := reloadTarget(flow.session, target, ifIdle)
	if match == nil {
		return 1
	}

	signal := "profile=" + match.Profile + "\nsession=" + match.SessionID
	if model, effort, ok := flow.session.sessionState(match.SessionID); ok {
		if match.Profile == "" || modelKnown(flow.env, match.Profile, model) != 1 {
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
	relayFile := filepath.Join(flow.env.dir, ".reswitch."+match.RelayID)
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

func reloadTarget(l *sessionState, target string, ifIdle bool) *LiveSession {
	report := (&verbCLI{env: l.env}).discoverSessions()
	match := findLiveSession(report.Sessions, target)
	if match == nil {
		l.env.err("no live ccmorph session matching '" + target + "'")
		return nil
	}
	if match.Private {
		l.env.err("cannot reload private session '" + target + "' (conversation is deleted on exit)")
		return nil
	}
	if !match.CanReload || match.RelayID == "" {
		l.env.err("session '" + target + "' was launched by an older ccmorph binary without in-place reload support; relaunch it manually")
		return nil
	}
	if match.SessionID == "" {
		l.env.err("session '" + target + "' has no Claude Code session id yet")
		return nil
	}
	if ifIdle && match.Details.Status != "idle" {
		st := match.Details.Status
		if st == "" {
			st = "unknown"
		}
		l.env.err("session '" + target + "' is not idle (status: " + st + ")")
		return nil
	}
	if match.Profile != "" && !checkReloadProfile(l, match.Profile) {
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

func checkReloadProfile(l *sessionState, name string) bool {
	if !profile.ValidName(name) || !l.env.exists(name) {
		l.env.err("profile '" + name + "' no longer exists")
		return false
	}
	f, ok := l.env.profiles.read(name)
	if !ok {
		return false
	}
	return l.hopCheck(name, f)
}

// execInstalled replaces this launcher process in-place with the currently
// installed `ccmorph` binary so a reload picks up upgrades, plugins, and fresh
// configuration without closing the terminal pane.
func (flow *verbCLI) execInstalled(next *relayNext) error {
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

	env := buildReloadEnv(os.Environ(), flow.env.libDir)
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
