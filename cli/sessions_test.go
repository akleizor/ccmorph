package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
)

func startTestSleepChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func writeTestProfile(t *testing.T, dir, name string) {
	t.Helper()
	conf := filepath.Join(dir, name+".conf")
	tok := "sk-ant-" + "oat01-test-token"
	if err := os.WriteFile(conf, []byte("type=token\ntoken="+tok+"\n"), 0o600); err != nil {
		t.Fatalf("write conf: %v", err)
	}
}

func writeClaudeLiveJSON(t *testing.T, cfgDir string, pid int, cs claudeSessionFile) {
	t.Helper()
	cs.PID = pid
	sdir := filepath.Join(cfgDir, "sessions")
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	b, err := json.Marshal(cs)
	if err != nil {
		t.Fatalf("marshal claude session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sdir, strconv.Itoa(pid)+".json"), b, 0o600); err != nil {
		t.Fatalf("write claude session: %v", err)
	}
}

func TestIsSessionOutdated(t *testing.T) {
	t.Parallel()
	if isSessionOutdated("0.6.64", "/bin/a", "0.6.64", "/bin/a", true) {
		t.Error("matching version/binary should not be outdated")
	}
	if !isSessionOutdated("0.6.63", "/bin/a", "0.6.64", "/bin/a", true) {
		t.Error("older version should be outdated")
	}
	if !isSessionOutdated("0.6.64", "/Cellar/0.6.63/bin", "0.6.64", "/Cellar/0.6.64/bin", true) {
		t.Error("different binary path should be outdated")
	}
	if !isSessionOutdated("0.6.64", "/bin/a", "0.6.64", "/bin/a", false) {
		t.Error("non-reloadable legacy session should be outdated")
	}

	// Hardlinked binaries (same inode, different path) are the same build.
	tmp := t.TempDir()
	binA := filepath.Join(tmp, "ccmorph")
	binB := filepath.Join(tmp, "ccmorph-core")
	if err := os.WriteFile(binA, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(binA, binB); err != nil {
		t.Fatal(err)
	}
	if isSessionOutdated("0.6.64", binA, "0.6.64", binB, true) {
		t.Error("hardlinked ccmorph and ccmorph-core should not be outdated")
	}
}

func TestCurrentCorePathPrefersLibexecCore(t *testing.T) {
	t.Parallel()
	libexec := t.TempDir()
	core := filepath.Join(libexec, "ccmorph-core")
	if err := os.WriteFile(core, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(core)
	if err != nil {
		want = core
	}
	l := &launcher{libexec: libexec}
	if got := l.currentCorePath(); got != want {
		t.Fatalf("currentCorePath() = %q, want %q", got, want)
	}
}

func TestSessionsListsLiveAndEnrichesClaudeState(t *testing.T) {
	dir := t.TempDir()
	profiles := t.TempDir()
	writeTestProfile(t, dir, "work")
	childPID := startTestSleepChild(t)

	cfgDir := filepath.Join(profiles, "work")
	writeClaudeLiveJSON(t, cfgDir, childPID, claudeSessionFile{
		SessionID:       "sess-live-1",
		CWD:             "/tmp/proj",
		Version:         "2.1.349",
		Name:            "Refactor relay",
		Status:          "idle",
		StatusUpdatedAt: 1798341214000,
	})

	l := &launcher{dir: dir, profileDirs: profiles, version: "0.6.64"}
	relayID := strconv.Itoa(os.Getpid()) + ".1798341214_000001.42"
	l.writeSessionRecord(sessionRecord{
		RelayID:   relayID,
		RelayPID:  os.Getpid(),
		ClaudePID: childPID,
		Version:   "0.6.63",
		Binary:    "/opt/homebrew/Cellar/ccmorph/0.6.63/libexec/ccmorph-core",
		Profile:   "work",
		ConfigDir: cfgDir,
		Flags:     []string{"--dangerously-skip-permissions"},
		StartedAt: 1798341214,
	})

	out, rc := captureStdout(t, func() int { return l.sessions([]string{"--json"}) })
	if rc != 0 {
		t.Fatalf("sessions --json rc = %d", rc)
	}
	var report SessionsReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode json: %v\nraw: %s", err, out)
	}
	if report.CurrentVersion != "0.6.64" {
		t.Errorf("current_version = %q, want 0.6.64", report.CurrentVersion)
	}
	if len(report.Sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(report.Sessions))
	}
	s := report.Sessions[0]
	if s.SessionID != "sess-live-1" || s.RelayID != relayID || s.ClaudePID != childPID {
		t.Errorf("unexpected identity: %+v", s)
	}
	if !s.Outdated || !s.CanReload || s.Status != "idle" || s.Name != "Refactor relay" {
		t.Errorf("unexpected metadata: %+v", s)
	}
	if !slices.Equal(s.Flags, []string{"--dangerously-skip-permissions"}) {
		t.Errorf("flags = %v", s.Flags)
	}

	human, rc := captureStdout(t, func() int { return l.sessions(nil) })
	if rc != 0 || !strings.Contains(human, "(outdated)") || !strings.Contains(human, "Refactor relay") {
		t.Errorf("human output rc=%d out=%q", rc, human)
	}
}

func TestReloadAtomicGuardsAndSignal(t *testing.T) {
	dir := t.TempDir()
	profiles := t.TempDir()
	writeTestProfile(t, dir, "work")
	childPID := startTestSleepChild(t)

	cfgDir := filepath.Join(profiles, "work")
	l := &launcher{dir: dir, profileDirs: profiles, version: "0.6.64"}
	relayID := strconv.Itoa(os.Getpid()) + ".1798341214_000002.99"
	l.writeSessionRecord(sessionRecord{
		RelayID:   relayID,
		RelayPID:  os.Getpid(),
		ClaudePID: childPID,
		Version:   "0.6.63",
		Profile:   "work",
		ConfigDir: cfgDir,
		StartedAt: 1798341214,
	})

	// 1. Busy session refused under --if-idle.
	writeClaudeLiveJSON(t, cfgDir, childPID, claudeSessionFile{
		SessionID: "sess-reload-1",
		Status:    "busy",
	})
	_, errText, rc := dispatchOutput(t, l, "reload", "sess-reload-1", "--if-idle")
	if rc != 1 || !strings.Contains(errText, "not idle") {
		t.Fatalf("busy --if-idle: rc=%d stderr=%q", rc, errText)
	}
	relayFile := filepath.Join(dir, ".reswitch."+relayID)
	if _, err := os.Stat(relayFile); !os.IsNotExist(err) {
		t.Fatalf("relay file must not be written when --if-idle refuses")
	}

	// 2. Private session refused.
	l.writeSessionRecord(sessionRecord{
		RelayID:   relayID,
		RelayPID:  os.Getpid(),
		ClaudePID: childPID,
		Version:   "0.6.63",
		Profile:   "work",
		ConfigDir: cfgDir,
		Private:   true,
		StartedAt: 1798341214,
	})
	writeClaudeLiveJSON(t, cfgDir, childPID, claudeSessionFile{
		SessionID: "sess-reload-1",
		Status:    "idle",
	})
	_, errText, rc = dispatchOutput(t, l, "reload", "sess-reload-1", "--if-idle")
	if rc != 1 || !strings.Contains(errText, "private") {
		t.Fatalf("private session: rc=%d stderr=%q", rc, errText)
	}

	// 3. Idle non-private session succeeds: writes reload=1 relay and signals Claude PID.
	l.writeSessionRecord(sessionRecord{
		RelayID:   relayID,
		RelayPID:  os.Getpid(),
		ClaudePID: childPID,
		Version:   "0.6.63",
		Profile:   "work",
		ConfigDir: cfgDir,
		Private:   false,
		StartedAt: 1798341214,
	})
	origKill := killProcess
	var killedPID int
	var killedSig syscall.Signal
	killProcess = func(pid int, sig syscall.Signal) error {
		killedPID, killedSig = pid, sig
		return nil
	}
	t.Cleanup(func() { killProcess = origKill })

	out, errText, rc := dispatchOutput(t, l, "reload", "sess-reload-1", "--if-idle", "--json")
	if rc != 0 {
		t.Fatalf("reload happy path: rc=%d stderr=%q out=%q", rc, errText, out)
	}
	if killedPID != childPID || killedSig != syscall.SIGTERM {
		t.Errorf("kill = (%d, %v), want (%d, SIGTERM)", killedPID, killedSig, childPID)
	}
	rs, err := util.ReadRelay(relayFile)
	if err != nil {
		t.Fatalf("ReadRelay: %v", err)
	}
	if rs.Profile != "work" || rs.Session != "sess-reload-1" || !rs.Reload {
		t.Errorf("relay = %+v", rs)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(out), &resp); err != nil || resp["reloaded"] != true {
		t.Errorf("json response = %q (err=%v)", out, err)
	}
}

func TestExecInstalledBuildsCleanEnvAndArgv(t *testing.T) {
	origExec := execSyscall
	origResolve := resolveExecBin
	t.Cleanup(func() {
		execSyscall = origExec
		resolveExecBin = origResolve
	})

	resolveExecBin = func() (string, error) { return "/opt/homebrew/bin/ccmorph", nil }
	var gotBin string
	var gotArgv, gotEnv []string
	execSyscall = func(argv0 string, argv []string, envv []string) error {
		gotBin, gotArgv, gotEnv = argv0, argv, envv
		return nil
	}

	t.Setenv("CCMORPH_LIB_DIR", "/opt/homebrew/Cellar/ccmorph/0.6.63/lib")
	t.Setenv("_CCMORPH_LAUNCH_PROFILE", "stale")
	t.Setenv("CCMORPH_RELAY_ID", "123.456.789")
	t.Setenv("KEEP_ME", "yes")

	l := &launcher{libDir: "/opt/homebrew/Cellar/ccmorph/0.6.63/lib"}
	err := l.execInstalled(&relayNext{
		profile: "work",
		session: "sid-1",
		args:    []string{"--dangerously-skip-permissions", "--resume", "sid-1"},
		reload:  true,
	})
	if err != nil {
		t.Fatalf("execInstalled: %v", err)
	}
	if gotBin != "/opt/homebrew/bin/ccmorph" {
		t.Errorf("bin = %q", gotBin)
	}
	wantArgv := []string{"ccmorph", "run", "work", "--", "--dangerously-skip-permissions", "--resume", "sid-1"}
	if !slices.Equal(gotArgv, wantArgv) {
		t.Errorf("argv = %v, want %v", gotArgv, wantArgv)
	}
	for _, kv := range gotEnv {
		if strings.HasPrefix(kv, "CCMORPH_LIB_DIR=") || strings.HasPrefix(kv, "_CCMORPH_") || strings.HasPrefix(kv, "CCMORPH_RELAY_ID=") {
			t.Errorf("stale env leaked into exec: %s", kv)
		}
	}
	if !slices.Contains(gotEnv, "KEEP_ME=yes") {
		t.Errorf("caller env KEEP_ME=yes was dropped")
	}
}

func TestGCStaleSweepsDeadSessionRecords(t *testing.T) {
	state := t.TempDir()
	profiles := t.TempDir()
	tmp := t.TempDir()
	sdir := filepath.Join(state, "sessions")
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatal(err)
	}
	dead := filepath.Join(sdir, "999999.1700000000_000001.1.json")
	if err := os.WriteFile(dead, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(dead, oldTime, oldTime)

	live := filepath.Join(sdir, strconv.Itoa(os.Getpid())+"."+strconv.FormatInt(time.Now().Unix(), 10)+"_000001.2.json")
	if err := os.WriteFile(live, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(live, oldTime, oldTime)

	util.GCStale(state, profiles, tmp)
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("dead session record was not reaped")
	}
	if _, err := os.Stat(live); err != nil {
		t.Errorf("live session record was reaped: %v", err)
	}
}
