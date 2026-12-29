package ops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/paths"
)

// A private view that cannot be built must say so and never print the hop's
// cache notice: the session it announces is not starting (#226).
func TestPrivateViewFailureSkipsTheNotice(t *testing.T) {
	real := filepath.Join(t.TempDir(), "demo")
	os.Mkdir(real, 0o300) // listable by no one: the view cannot link its entries
	t.Cleanup(func() { os.Chmod(real, 0o700) })
	t.Setenv("CLAUDE_CONFIG_DIR", real)
	t.Setenv("TMPDIR", t.TempDir())
	said := false
	var errw strings.Builder
	if rc := privateSession("/bin/true", nil, "", func() { said = true }, &errw); rc != 1 || said {
		t.Fatalf("rc %d, notice printed %v", rc, said)
	}
	if !strings.Contains(errw.String(), "private view") {
		t.Errorf("stderr %q", errw.String())
	}
}

// The launch env comes from a 0600 file that is removed on read, never from the
// helper's argument vector (#112).
func TestSessionEnvComesFromAPrivateFileAndIsRemoved(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte("A=1\x00B=x\ny\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readSessionEnv(path)
	if err != nil || strings.Join(got, "|") != "A=1|B=x\ny" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("env file left behind: %v", err)
	}
	loose := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(loose, []byte("A=1\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The write is masked by the runner's umask (077 lands it 0600, and the
	// refusal below never happens), so the fixture pins its mode itself (#142).
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readSessionEnv(loose); err == nil {
		t.Fatal("a world-readable env file was accepted")
	}
}

// A private session still starts when TMPDIR cannot be written: the view falls
// back to the run/ root the launch env file already uses (#112), handed over by
// the launcher or, from an older one, derived from the state dir, and is removed
// when claude exits (#140).
func TestPrivateViewStartsUnderTheStateRunDirWhenTmpdirCannotBeWritten(t *testing.T) {
	for _, handed := range []bool{true, false} {
		name := "key-from-launcher"
		if !handed {
			name = "older-launcher-no-key"
		}
		t.Run(name, func(t *testing.T) {
			real := filepath.Join(t.TempDir(), "demo")
			os.Mkdir(real, 0o700)
			ro, state, scratch := t.TempDir(), t.TempDir(), t.TempDir()
			os.Chmod(ro, 0o555)
			t.Cleanup(func() { os.Chmod(ro, 0o755) })
			t.Setenv("TMPDIR", ro)
			t.Setenv("CLAUDE_CONFIG_DIR", real)
			runDir := ""
			if handed {
				runDir = filepath.Join(state, "run")
			} else {
				t.Setenv("CCMORPH_STATE_DIR", state)
			}
			out := filepath.Join(scratch, "view")
			script := filepath.Join(scratch, "claude")
			os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s' \"$CLAUDE_CONFIG_DIR\" > '"+out+"'; exit 7\n"), 0o755)
			if rc := privateSession(script, nil, runDir, func() {}, &strings.Builder{}); rc != 7 {
				t.Fatalf("rc %d, want claude's own 7", rc)
			}
			b, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(b); !strings.HasPrefix(got, filepath.Join(state, "run", "ccmorph-private.")) {
				t.Errorf("view %q, want under %s", got, filepath.Join(state, "run"))
			}
			if left, _ := filepath.Glob(filepath.Join(state, "run", "ccmorph-private.*")); len(left) != 0 {
				t.Errorf("view left behind: %q", left)
			}
		})
	}
}

// waitForPrivateOwner is the stub's bounded wait for a non-empty owner record:
// bounded so a missing owner reaches the assertion, and waiting only on the
// owner lets a missing start mark reach the assertion that checks it.
func waitForPrivateOwner() string {
	return "i=0\nwhile [ ! -s \"$d/" + paths.PrivateOwner + "\" ] && [ $i -lt 500 ]; do sleep 0.01; i=$((i+1)); done\n"
}

// A live private session's view names the claude that runs from it, so the
// stale sweep can tell it from an orphaned one however long the session runs
// (#166): the record holds the child claude's pid, not this helper's — a
// SIGKILL can take the helper while claude lives on, and the view must follow
// claude, not the helper. Beside it sits the kernel's mark of when that claude
// started, which the sweep reads again to tell it from a later process that
// took the number (#218).
func TestPrivateViewNamesTheClaudeThatRunsFromIt(t *testing.T) {
	real := filepath.Join(t.TempDir(), "demo")
	os.Mkdir(real, 0o700)
	t.Setenv("CLAUDE_CONFIG_DIR", real)
	t.Setenv("TMPDIR", t.TempDir())
	out := filepath.Join(t.TempDir(), "seen")
	script := filepath.Join(t.TempDir(), "claude")
	// The stub waits for the owner record the helper writes once it has started
	// claude, then reports its own pid beside it: the two must be one process.
	os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' \"$$\" > '"+out+"'\n"+
		"d=$(dirname \"$CLAUDE_CONFIG_DIR\")\n"+
		waitForPrivateOwner()+
		"cat \"$d/"+paths.PrivateOwner+"\" 2>/dev/null >> '"+out+"'\nprintf '\\n' >> '"+out+"'\n"+
		"cat \"$d/"+paths.PrivateOwnerStart+"\" 2>/dev/null >> '"+out+"'\nexit 7\n"), 0o755)
	if rc := privateSession(script, nil, "", func() {}, &strings.Builder{}); rc != 7 {
		t.Fatalf("rc %d, want claude's own 7", rc)
	}
	b, _ := os.ReadFile(out)
	f := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(f) != 3 || f[0] == "" || f[0] != f[1] || f[2] == "" {
		t.Fatalf("owner record %q, want the pid of the claude that ran and its start mark", string(b))
	}
}

// The owner record and its start mark must stay readable to the session and
// the stale sweep whatever umask the helper inherits: a restrictive mask must
// not hide the record or leave a file that exists with no content.
func TestPrivateViewOwnerRecordsSurviveMaskingUmask(t *testing.T) {
	real := filepath.Join(t.TempDir(), "demo")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	tmpRoot := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", real)
	t.Setenv("TMPDIR", tmpRoot)
	out := filepath.Join(t.TempDir(), "seen")
	script := filepath.Join(t.TempDir(), "claude")
	body := "#!/bin/sh\nprintf '%s\\n' \"$$\" > '" + out + "'\n" +
		"d=$(dirname \"$CLAUDE_CONFIG_DIR\")\n" +
		waitForPrivateOwner() +
		"cat \"$d/" + paths.PrivateOwner + "\" 2>/dev/null >> '" + out + "'\nprintf '\\n' >> '" + out + "'\n" +
		"cat \"$d/" + paths.PrivateOwnerStart + "\" 2>/dev/null >> '" + out + "'\nprintf '\\n' >> '" + out + "'\n" +
		"exit 7\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	old := syscall.Umask(0o477)
	defer syscall.Umask(old)
	rc := privateSession(script, nil, "", func() {}, &strings.Builder{})
	syscall.Umask(old)
	if ents, err := os.ReadDir(tmpRoot); err == nil {
		for _, e := range ents {
			d := filepath.Join(tmpRoot, e.Name())
			_ = os.Chmod(filepath.Join(d, filepath.Base(real)), 0o700)
			_ = os.Chmod(d, 0o700)
			_ = os.RemoveAll(d)
		}
	}
	if err := os.Chmod(out, 0o600); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	f := strings.Split(strings.TrimSpace(string(b)), "\n")
	if rc != 7 {
		t.Fatalf("rc %d, want claude's own 7", rc)
	}
	if len(f) != 3 || f[0] == "" || f[0] != f[1] || f[2] == "" {
		t.Fatalf("owner record %q, want the pid of the claude that ran and its start mark", string(b))
	}
}

func TestPrivateViewLinksConfigButNotSessionState(t *testing.T) {
	real := filepath.Join(t.TempDir(), "demo")
	for _, n := range []string{"settings.json", "projects", ".claude.json"} {
		os.MkdirAll(filepath.Join(real, n), 0o700)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", real)
	t.Setenv("TMPDIR", t.TempDir())
	out := filepath.Join(t.TempDir(), "seen")
	script := filepath.Join(t.TempDir(), "claude")
	os.WriteFile(script, []byte("#!/bin/sh\nls -A \"$CLAUDE_CONFIG_DIR\" > '"+out+"'; echo \"$CLAUDE_SECURESTORAGE_CONFIG_DIR\" >> '"+out+"'; exit 7\n"), 0o755)
	// The end notice rides the same writer every other private-session message
	// rides, so this test sees exactly what the terminal sees (#292).
	var end strings.Builder
	if rc := privateSession(script, nil, "", func() {}, &end); rc != 7 {
		t.Fatalf("rc %d, want claude's own 7", rc)
	}
	b, _ := os.ReadFile(out)
	if got := string(b); got != ".claude.json\nsettings.json\n"+real+"\n" {
		t.Errorf("view saw %q", got)
	}
	// The session's end says what the deleted view means for the person at the
	// terminal: the conversation is gone, and no resume command survives (#292).
	if e := end.String(); !strings.Contains(e, "conversation was deleted") || !strings.Contains(e, "private=1") {
		t.Errorf("end said %q", e)
	}
}

func TestClaudeSessionPreservesUsageTagsForThisLaunchAndClearsOnNestedLaunch(t *testing.T) {
	binDir := t.TempDir()
	out := filepath.Join(t.TempDir(), "env.out")
	claude := filepath.Join(binDir, "claude")
	os.WriteFile(claude, []byte("#!/bin/sh\nprintf 'TASK=<%s> U_TASK=<%s> U_ATT=<%s> U_PAR=<%s>\n' "+
		"\"${CCMORPH_TASK-unset}\" \"${_CCMORPH_USAGE_TASK-unset}\" \"${_CCMORPH_USAGE_ATTEMPT-unset}\" \"${_CCMORPH_USAGE_PARENT-unset}\" > '"+out+"'\n"), 0o755)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	launchKeys := "ANTHROPIC_MODEL CLAUDE_CODE_AUTO_COMPACT_WINDOW CCMORPH_ADVISE CCMORPH_PROFILE CCMORPH_TASK CCMORPH_ATTEMPT _CCMORPH_USAGE_TASK _CCMORPH_USAGE_ATTEMPT _CCMORPH_USAGE_PARENT"
	runSession := func(envExtra []string, entries ...string) string {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestClaudeSessionHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_SESSION_HELPER=1")
		cmd.Env = append(cmd.Env, envExtra...)
		cmd.Env = append(cmd.Env, "SESSION_HELPER_ARGS="+strings.Join(append([]string{"", "", "", launchKeys}, append(entries, "--")...), "\x1f"))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("helper failed: %v\n%s", err, b)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}

	// Launch 1: caller had CCMORPH_TASK; claude-session clears CCMORPH_TASK while delivering _CCMORPH_USAGE_* to hooks.
	got1 := runSession(
		[]string{"CCMORPH_TASK=stark-1849", "CCMORPH_ATTEMPT=2"},
		"_CCMORPH_USAGE_TASK=stark-1849", "_CCMORPH_USAGE_ATTEMPT=2", "_CCMORPH_USAGE_PARENT=parent-1",
	)
	if got1 != "TASK=<unset> U_TASK=<stark-1849> U_ATT=<2> U_PAR=<parent-1>" {
		t.Fatalf("outer session saw %q", got1)
	}
	// Launch 2 (nested inside Launch 1): outer _CCMORPH_USAGE_* must be cleared when nested launch carries none.
	got2 := runSession([]string{"_CCMORPH_USAGE_TASK=stark-1849", "_CCMORPH_USAGE_ATTEMPT=2", "_CCMORPH_USAGE_PARENT=parent-1"})
	if got2 != "TASK=<unset> U_TASK=<unset> U_ATT=<unset> U_PAR=<unset>" {
		t.Fatalf("nested session leaked outer tags: %q", got2)
	}
}

func TestClaudeSessionHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SESSION_HELPER") != "1" {
		return
	}
	args := strings.Split(os.Getenv("SESSION_HELPER_ARGS"), "\x1f")
	os.Exit(claudeSession(args, os.Stdin, os.Stdout, os.Stderr))
}

func TestMeteredBudgetNeverReachesSession(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\nexec /usr/bin/env\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestClaudeSessionHelperProcess$")
	args := []string{"", "", strings.Join(profile.LaunchEnv(), " "), "", budget.MeteredReserveEnv + "=2", "--"}
	cmd.Env = []string{"PATH=" + dir, "GO_WANT_SESSION_HELPER=1", "SESSION_HELPER_ARGS=" + strings.Join(args, "\x1f"), budget.MeteredBudgetEnv + "=1", budget.MeteredReserveEnv + "=1"}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains("\n"+string(out), "\nCCMORPH_METERED_") {
		t.Fatalf("session budget leak or exec failure: %v", err)
	}
}
