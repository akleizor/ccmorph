package cli

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/akleizor/ccmorph/agentproxy"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

func TestStopHelpersConcurrent(t *testing.T) {
	t.Parallel()
	s := newLaunchController(&runtimeEnv{}).session
	*s.routes.provider = providerState{active: "codex", port: "1234", key: "test-key"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s.stopHelpers()
		}()
	}
	close(start)
	wg.Wait()
	if s.routes.providerSnapshot() != (providerState{}) {
		t.Fatal("provider route still attached after both callers stopped")
	}
}

func TestStopHelpersWaitsForInProgressTeardown(t *testing.T) {
	t.Parallel()
	s := newLaunchController(&runtimeEnv{}).session
	entered, release := make(chan struct{}), make(chan struct{})
	s.routes.adapter.guardedStop = func() {
		close(entered)
		<-release
	}
	stopped := make(chan struct{})
	go func() {
		s.stopHelpers()
		close(stopped)
	}()
	<-entered

	second := make(chan struct{})
	go func() {
		s.stopHelpers()
		close(second)
	}()
	select {
	case <-second:
		t.Error("second caller returned while the first was still stopping the adapter")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	<-stopped
	<-second
}

func TestEnvHelpersReadTheLastValue(t *testing.T) {
	t.Parallel()
	env := []string{"A=1", "B=x=y", "A=2"}
	if v, ok := wire.EnvGet(env, "A"); !ok || v != "2" {
		t.Fatalf("A=%q %v", v, ok)
	}
	if v, _ := wire.EnvGet(env, "B"); v != "x=y" {
		t.Fatalf("B=%q", v)
	}
	if got := wire.EnvDrop(env, "A"); !slices.Equal(got, []string{"B=x=y"}) {
		t.Fatalf("drop: %q", got)
	}
	if authKey([]string{"ANTHROPIC_AUTH_TOKEN=t"}) != "t" || authKey([]string{"ANTHROPIC_AUTH_TOKEN=t", "ANTHROPIC_API_KEY=k"}) != "k" {
		t.Fatal("authKey must prefer the API key")
	}
}

func TestProjectionStripsEveryLaunchKey(t *testing.T) {
	t.Parallel()
	got := projectionArgs([]string{"--acw", "none"}, []string{"A=1", "junk", "B="})
	if !slices.Equal(got, []string{"--acw", "none", "--strip", "A", "--strip", "B"}) {
		t.Fatalf("got %q", got)
	}
}

// A stub ccmorph that records its argument vector and one environment value.
func stubCore(t *testing.T, envVar string) (dir string, argv func() string, env func() string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "libexec")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	read := func(name string) func() string {
		return func() string {
			b, _ := os.ReadFile(filepath.Join(dir, name))
			return string(b)
		}
	}
	body := "#!/bin/sh\n"
	body += "for a do printf '%s\\n' \"$a\"; done > '" + filepath.Join(dir, "argv.log") + "'\n"
	if envVar != "" {
		body += "printf '%s' \"${" + envVar + "-}\" > '" + filepath.Join(dir, "env.log") + "'\n"
		body += "printf 'A=1\\000.'\n" // launch-env's NUL-joined answer
	}
	// A session env file (the 8th operand, after --internal) is copied, with its mode, while it exists.
	// cp -p keeps the mode: the Go side then reads it back, so the check is the
	// same on BSD and GNU userlands.
	body += "if [ -n \"${8-}\" ]; then cp -p \"$8\" '" + filepath.Join(dir, "file.log") + "'; fi\n"
	// Hold syscall.ForkLock across open+write+close so a concurrent t.Parallel()
	// fork on Linux cannot inherit the write fd and trigger ETXTBSY when the
	// stub is executed immediately (golang/go#22315); matches the repo pattern
	// in cli/ops/adapter_start_test.go and cli/context_test.go.
	syscall.ForkLock.Lock()
	err := os.WriteFile(coreBin(dir), []byte(body), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	envf := read("env.log")
	if envVar == "" {
		envf = func() string { return "" }
	}
	return dir, read("argv.log"), envf
}

// route points Claude Code at the local bridge with its key, in process: the key
// is never on any argument vector (#112).
func TestRoutePointsAtTheBridgeWithItsKey(t *testing.T) {
	t.Parallel()
	l := &launcher{}
	got, ok := l.runner().route([]string{"A=1"}, "9", "bridge-key", false)
	if !ok {
		t.Fatal("route failed")
	}
	if !slices.Equal(got, []string{"A=1", "ANTHROPIC_BASE_URL=http://127.0.0.1:9", "ANTHROPIC_API_KEY=bridge-key"}) {
		t.Fatalf("route returned %q", got)
	}
}

// runClaude hands the launch environment to claude-session through a 0600 file
// whose path is the only thing on the argument vector (#112).
func TestRunClaudeKeepsTheLaunchEnvironmentOffTheCommandLine(t *testing.T) {
	t.Parallel()
	const key = "sk-ARGV-CANARY-launch-112"
	dir, argv, _ := stubCore(t, "")
	l := &launcher{libexec: dir}
	if rc := l.runner().runClaude([]string{"ANTHROPIC_API_KEY=" + key, "FOO=1"}, []string{"--model", "x"}); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	seen := argv()
	if strings.Contains(seen, key) {
		t.Fatalf("credential on the command line: %q", seen)
	}
	// `--internal util claude-session <tuning> <profile> <launch> <backend> <env file> -- ...`
	fields := strings.Split(strings.TrimSuffix(seen, "\n"), "\n")
	if len(fields) < 10 || fields[0] != "--internal" || fields[2] != "claude-session" || fields[8] != "--" {
		t.Fatalf("argv %q", seen)
	}
	envFile := fields[7]
	copied, err := os.Stat(filepath.Join(dir, "file.log"))
	if err != nil {
		t.Fatalf("the stub did not see the session env file: %v", err)
	}
	if copied.Mode().Perm() != 0o600 {
		t.Fatalf("session env file mode %o", copied.Mode().Perm())
	}
	body, _ := os.ReadFile(filepath.Join(dir, "file.log"))
	if !strings.Contains(string(body), "ANTHROPIC_API_KEY="+key) || !strings.Contains(string(body), "FOO=1") {
		t.Fatalf("session env file holds %q", body)
	}
	if _, err := os.Stat(envFile); !os.IsNotExist(err) {
		t.Fatalf("session env file %q left behind: %v", envFile, err)
	}
}

// A launch still starts Claude Code when TMPDIR cannot be written: the env file
// falls back to the state dir, never to the argument vector (#112).
func TestRunClaudeStartsWhenTmpdirCannotBeWritten(t *testing.T) {
	const key = "canary-key-112"
	ro := t.TempDir()
	os.Chmod(ro, 0o555)
	t.Cleanup(func() { os.Chmod(ro, 0o755) })
	dir, argv, _ := stubCore(t, "")
	state := filepath.Join(t.TempDir(), "state")
	t.Setenv("TMPDIR", ro)
	l := &launcher{libexec: dir, dir: state}
	if rc := l.runner().runClaude([]string{"ANTHROPIC_API_KEY=" + key}, nil); rc != 0 {
		t.Fatalf("claude did not start with an unwritable TMPDIR: rc %d", rc)
	}
	if strings.Contains(argv(), key) {
		t.Fatalf("credential on the command line: %q", argv())
	}
	copied, err := os.Stat(filepath.Join(dir, "file.log"))
	if err != nil || copied.Mode().Perm() != 0o600 {
		t.Fatalf("session env file: %v, %v", err, copied)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "file.log"))
	if !strings.Contains(string(b), "ANTHROPIC_API_KEY="+key) {
		t.Fatalf("session env file holds %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(state, "run", "ccmorph-session-env.*")); len(left) != 0 {
		t.Fatalf("env file left behind: %q", left)
	}
}

// readEndedSession returns the session id Claude Code's SessionEnd hook left
// for the claude that ran as pid, and consumes the record: a launcher that
// died is swept by gc-stale, never re-read. The file sits in a shared TMPDIR
// anyone can write, so a record that is not a session id reads as no session
// rather than reaching the terminal (#285); a name that is not a regular file
// — a link another account planted, or a FIFO that would wait for a writer —
// reads as no record rather than being followed or waited on, and neither does
// a file another account wrote or group and others can write (#410).
func TestReadEndedSession(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	f := filepath.Join(tmp, "ccmorph-session-end.4194304")
	if err := os.WriteFile(f, []byte(" sid-285 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readEndedSession(4194304); got != "sid-285" {
		t.Fatalf("read %q", got)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("record left behind: %v", err)
	}
	if err := os.WriteFile(f, []byte("not a session id"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readEndedSession(4194304); got != "" {
		t.Fatalf("a record that is not a session id read as %q", got)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatalf("record left behind: %v", err)
	}
	if got := readEndedSession(4194305); got != "" {
		t.Fatalf("another session's record read as %q", got)
	}
	// A record anyone could rewrite is not this account's own record: the hook
	// writes its own through mktemp, 0600. An own record others may read but
	// not write is still the hook's (#410).
	if err := os.WriteFile(f, []byte("sid-410"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0o666); err != nil {
		t.Fatal(err)
	}
	if got := readEndedSession(4194304); got != "" {
		t.Fatalf("a record anyone can write read as %q", got)
	}
	if err := os.Chmod(f, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readEndedSession(4194304); got != "sid-410" {
		t.Fatalf("a record this account owns and others cannot write read as %q", got)
	}
	if err := syscall.Mkfifo(f, 0o600); err != nil {
		t.Fatal(err)
	}
	fifoWriter(f, "sid-410")
	if got := readEndedSession(4194304); got != "" {
		t.Fatalf("a fifo at the record's name read as %q", got)
	}
}

// realTempDir is t.TempDir with its links resolved: macOS spells it under
// /var, a link to /private/var, and readEndedTranscript returns resolved paths.
func realTempDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// fifoWriter answers a reader that opens the FIFO at path, so a reader that
// wrongly takes the FIFO for a record completes instead of hanging the test:
// it writes body and closes. A reader that refuses the FIFO never opens it, so
// the writer stays where it is; nothing waits on it.
func fifoWriter(path, body string) {
	go func() {
		w, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		_, _ = w.WriteString(body)
		w.Close()
	}()
}

// runClaude reads the record the SessionEnd hook of the claude it waited on
// leaves behind, so the launcher can print the command that resumes that
// session on its profile (#285). The stub is the whole child: its own pid is
// the pid the record is keyed by.
func TestRunClaudeReadsTheEndedSessionRecord(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nprintf %s sid-285 > \"$TMPDIR/ccmorph-session-end.$$\"\n"
	if err := os.WriteFile(coreBin(dir), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", t.TempDir())
	l := &launcher{libexec: dir}
	if rc := l.runner().runClaude(nil, nil); rc != 0 {
		t.Fatalf("rc %d", rc)
	}
	if l.run.ended != "sid-285" {
		t.Fatalf("ended session %q", l.run.ended)
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "ccmorph-session-end.*")); len(left) != 0 {
		t.Fatalf("records left behind: %q", left)
	}
}

// The hint may only offer a session Claude Code can resume. Claude Code names
// the transcript of the session its SessionEnd hook reports: one that holds no
// conversation — empty, or never written — belongs to a session closed before
// its first message (or a resume of an id Claude Code could not find), whose id
// draws Claude Code's own "No conversation found", and the failed resume run
// would print the same unusable command again (#359). A session that spoke keeps
// its hint (#285), and so does one whose record names no transcript: nothing
// says it is empty. A transcript path that is a FIFO is not read at all: it
// would wait for a writer that never comes and hang the launch (#410).
func TestResumeHintNeedsAConversationToOffer(t *testing.T) {
	dir := t.TempDir()
	// The record a first message writes: the identity a --resume looks for (#288).
	spoken := `{"type":"user","sessionId":"sid-359","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "spoken.jsonl"), []byte(spoken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "quiet.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	fifoWriter(fifo, spoken)
	hint := "\nccmorph: resume: ccmorph run work --resume sid-359\n"
	for _, c := range []struct {
		name       string
		transcript string
		want       string
	}{
		{"a session that spoke", filepath.Join(dir, "spoken.jsonl"), hint},
		{"a session that ended before its first message", filepath.Join(dir, "quiet.jsonl"), ""},
		{"a session whose transcript was never written", filepath.Join(dir, "ghost.jsonl"), ""},
		{"a record that names no transcript", "", hint},
		{"a transcript that is a fifo", fifo, ""},
	} {
		l := &launcher{run: sessionRunState{ended: "sid-359", endedTranscript: c.transcript}}
		if out, _ := captureStdout(t, func() int { l.runner().resumeHint("work"); return 0 }); out != c.want {
			t.Errorf("%s: hint printed %q, want %q", c.name, out, c.want)
		}
		if l.run.ended != "" || l.run.endedTranscript != "" {
			t.Errorf("%s: the hint prints once, but left %q %q", c.name, l.run.ended, l.run.endedTranscript)
		}
	}
}

// readEndedTranscript returns the transcript path Claude Code gave the
// SessionEnd hook for the claude that ran as pid, and consumes the file the
// hook kept it in: a launcher that died is swept by gc-stale, never re-read.
// Input that is not Claude Code's JSON reads as no transcript (#359), and a
// name that is not this account's own regular file — a link another account
// planted, a FIFO that would wait for a writer, or a file that account may
// write — reads as no input rather than being followed or waited on (#410).
// The one path the input may name is a transcript inside a store Claude Code
// writes this account's sessions to; anything else, however large, is not read
// at all (#410).
func TestReadEndedTranscript(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	home := realTempDir(t)
	t.Setenv("HOME", home)
	spoken := filepath.Join(home, ".claude", "projects", "p", "sid-359.jsonl")
	f := filepath.Join(tmp, "ccmorph-session-end.4194304.json")
	for _, c := range []struct{ name, body, want string }{
		{"claude code's input", `{"session_id":"sid-359","transcript_path":"` + spoken + `","hook_event_name":"SessionEnd"}`, spoken},
		{"a transcript outside Claude Code's stores", `{"session_id":"sid-359","transcript_path":"/p/sid-359.jsonl"}`, ""},
		{"input that is not json", "not json", ""},
		{"empty input", "", ""},
	} {
		if err := os.WriteFile(f, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readEndedTranscript(4194304, ""); got != c.want {
			t.Errorf("%s: read %q, want %q", c.name, got, c.want)
		}
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Errorf("%s: file left behind: %v", c.name, err)
		}
	}
	if got := readEndedTranscript(4194305, ""); got != "" {
		t.Fatalf("another session's input read as %q", got)
	}
	// A profile keeps its sessions under its own config dir; that store is
	// trusted as Claude Code's own is.
	profiles := realTempDir(t)
	profileTranscript := filepath.Join(profiles, "work", "projects", "p", "sid-359.jsonl")
	if err := os.MkdirAll(filepath.Dir(profileTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(`{"session_id":"sid-359","transcript_path":"`+profileTranscript+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readEndedTranscript(4194304, profiles); got != profileTranscript {
		t.Fatalf("a profile's transcript read as %q, want %q", got, profileTranscript)
	}
	if err := syscall.Mkfifo(f, 0o600); err != nil {
		t.Fatal(err)
	}
	fifoWriter(f, `{"session_id":"sid-410","transcript_path":"`+spoken+`"}`)
	if got := readEndedTranscript(4194304, ""); got != "" {
		t.Fatalf("a fifo at the input's name read as %q", got)
	}
}

// The record names sit in a shared TMPDIR, where another account can write
// first. Only a record this account owned is trusted, because a planted one
// can name any transcript it likes and would steer the launch's read (#410).
func TestTheSessionEndChannelRefusesARecordAnotherAccountWrote(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	id := filepath.Join(tmp, "ccmorph-session-end.4194304")
	in := id + ".json"
	if err := os.WriteFile(id, []byte("sid-410"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in, []byte(`{"session_id":"sid-410","transcript_path":"/p/sid-410.jsonl"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := recordOwner
	recordOwner = func() int { return os.Geteuid() + 1 }
	defer func() { recordOwner = prev }()
	if got := readEndedSession(4194304); got != "" {
		t.Fatalf("a record another account wrote read as %q", got)
	}
	if got := readEndedTranscript(4194304, ""); got != "" {
		t.Fatalf("an input another account wrote read as %q", got)
	}
}

// A hop carries a session into the target profile's projects with a symlink,
// and Claude Code writes that session's transcript through it, so a valid
// SessionEnd input names the link. The reader resolves it to the real
// transcript instead of dropping the hint for a carried conversation (#410).
func TestAResumeHintFollowsACarriedSessionLink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	profiles := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "proj")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	real := filepath.Join(dir, "s1.jsonl")
	if err := os.WriteFile(real, []byte(spoken), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{profileDirs: profiles, run: sessionRunState{ended: "s1"}}
	if err := l.runtimeEnv().history().carrySessionFor("s1", filepath.Join(profiles, "work", "projects"), true); err != nil {
		t.Fatal("the session must be carried into the target profile", err)
	}
	link := filepath.Join(profiles, "work", "projects", "proj", "s1.jsonl")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("carrySession must leave a link at %s: %v", link, err)
	}
	f := filepath.Join(tmp, "ccmorph-session-end.42.json")
	if err := os.WriteFile(f, []byte(`{"session_id":"s1","transcript_path":"`+link+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	l.run.endedTranscript = readEndedTranscript(42, profiles)
	out, _ := captureStdout(t, func() int { l.runner().resumeHint("work"); return 0 })
	hint := "\nccmorph: resume: ccmorph run work --resume s1\n"
	if out != hint {
		t.Fatalf("a carried conversation lost its resume hint: %q", out)
	}
}

// A profile's env may point CLAUDE_CONFIG_DIR somewhere of its own, and Claude
// Code writes that session's transcript there. The session-end reader trusts
// that effective store: an empty transcript in it must not offer a resume
// command, and a spoken one must (#410).
func TestAnEndedSessionReadsTheConfiguredStore(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	cfg := filepath.Join(root, "custom")
	transcript := filepath.Join(cfg, "projects", "proj", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	libexec := filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nf=\"$TMPDIR/ccmorph-session-end.$$\"\nprintf s1 > \"$f\"\n" +
		"printf '%s' '{\"session_id\":\"s1\",\"transcript_path\":\"" + transcript + "\"}' > \"$f.json\"\n"
	if err := os.WriteFile(coreBin(libexec), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	hint := "\nccmorph: resume: ccmorph run work --resume s1\n"
	for _, c := range []struct{ name, body, want string }{
		{"an empty transcript in the configured store", "", ""},
		{"a spoken transcript in the configured store", spoken, hint},
	} {
		if err := os.WriteFile(transcript, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		l := &launcher{libexec: libexec, profileDirs: filepath.Join(root, "profiles")}
		if rc := l.runner().runClaude([]string{"CLAUDE_CONFIG_DIR=" + cfg}, nil); rc != 0 {
			t.Fatalf("%s: launch rc %d", c.name, rc)
		}
		if out, _ := captureStdout(t, func() int { l.runner().resumeHint("work"); return 0 }); out != c.want {
			t.Errorf("%s: hint %q, want %q", c.name, out, c.want)
		}
	}
}

func TestNestedEdgeEnvOnlyBehindTheLoopbackEdge(t *testing.T) {
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "X=1\nY=2\nZ=3")
	t.Setenv("https_proxy", "")
	t.Setenv("HTTPS_PROXY", "http://example.com:8080")
	if got := nestedEdgeEnv("X"); got != nil {
		t.Fatalf("a remote proxy must add nothing, got %q", got)
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670/")
	if got := nestedEdgeEnv("X", "Z"); !slices.Equal(got, []string{"X=1", "Z=3"}) {
		t.Fatalf("got %q", got)
	}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:70000")
	if got := nestedEdgeEnv("X"); got != nil {
		t.Fatalf("an out-of-range port must add nothing, got %q", got)
	}
}

func TestNamedLaunchClearsEdgeMarkersWhenHostProxyReplacesLoopback(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	dir := filepath.Join(root, "state")
	profiles := filepath.Join(root, "profiles")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tok.conf"), []byte("type=token\ntoken=tok-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1")
	t.Setenv("CLAUDE_CODE_TETHER_LIVE", "0")
	t.Setenv("NODE_EXTRA_CA_CERTS", agentproxy.BridgeCAPath(agentproxy.BridgeDir(root)))
	t.Setenv("HTTPS_PROXY", "http://100.100.14.24:3128")
	t.Setenv("https_proxy", "")

	l := &launcher{dir: dir, profileDirs: profiles, libDir: filepath.Join(root, "lib"), libexec: filepath.Join(root, "libexec")}
	plan, rc := l.controller().resolveLaunch("tok", false, false, []string{"-p", "hi"})
	if rc != 0 || plan == nil {
		t.Fatalf("resolveLaunch rc=%d plan=%v", rc, plan)
	}
	os.Remove(plan.relayFile)
	if v := os.Getenv("CCMORPH_EDGE_ROUTE_ENV"); v != "" {
		t.Fatalf("CCMORPH_EDGE_ROUTE_ENV leaked: %q", v)
	}
	if v := os.Getenv("CLAUDE_CODE_TETHER_LIVE"); v != "" {
		t.Fatalf("CLAUDE_CODE_TETHER_LIVE leaked: %q", v)
	}
	if v := os.Getenv("NODE_EXTRA_CA_CERTS"); v != "" {
		t.Fatalf("edge NODE_EXTRA_CA_CERTS leaked: %q", v)
	}
	if got := os.Getenv("HTTPS_PROXY"); got != "http://100.100.14.24:3128" {
		t.Fatalf("host HTTPS_PROXY was overwritten or cleared: %q", got)
	}
}

func TestNamedLaunchLeavingEdgeAppliesHostLocalProxy(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	dir := filepath.Join(root, "state")
	profiles := filepath.Join(root, "profiles")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tok.conf"), []byte("type=token\ntoken=tok-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local.sh"), []byte("export HTTPS_PROXY='http://100.100.14.24:3128'\nexport NO_PROXY='exempt.test'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1")
	t.Setenv("CLAUDE_CODE_TETHER_LIVE", "0")
	t.Setenv("NODE_EXTRA_CA_CERTS", agentproxy.BridgeCAPath(agentproxy.BridgeDir(root)))
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:47670")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "localhost,127.0.0.1,::1")

	l := &launcher{dir: dir, profileDirs: profiles, libDir: filepath.Join(root, "lib"), libexec: filepath.Join(root, "libexec")}
	plan, rc := l.controller().resolveLaunch("tok", false, false, []string{"-p", "hi"})
	if rc != 0 || plan == nil {
		t.Fatalf("resolveLaunch rc=%d plan=%v", rc, plan)
	}
	os.Remove(plan.relayFile)
	if v := os.Getenv("CCMORPH_EDGE_ROUTE_ENV"); v != "" {
		t.Fatalf("CCMORPH_EDGE_ROUTE_ENV leaked: %q", v)
	}
	if got := os.Getenv("HTTPS_PROXY"); got != "http://100.100.14.24:3128" {
		t.Fatalf("host HTTPS_PROXY not restored after leaving RC edge: got %q", got)
	}
	if got := os.Getenv("NO_PROXY"); got != "exempt.test" {
		t.Fatalf("host NO_PROXY not restored after leaving RC edge: got %q", got)
	}
}

// GH-113: the state dir is a literal path, not pattern syntax. A bracket in it
// matched nothing and a * or ? swallowed sibling directories; ccm[6], ccm* and
// ccm? all match the sibling name ccm6.
func TestConfNamesToleratesGlobMetacharactersInTheStateDir(t *testing.T) {
	t.Parallel()
	for _, meta := range []string{"[6]", "*", "?"} {
		root := t.TempDir()
		dir := filepath.Join(root, "ccm"+meta)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tok.conf"), []byte("type=token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		decoy := filepath.Join(root, "ccm6")
		if err := os.MkdirAll(decoy, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(decoy, "phantom.conf"), []byte("type=token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l := &launcher{dir: dir}
		if got := l.verbs().profiles.confNames(); !slices.Equal(got, []string{"tok"}) {
			t.Fatalf("state dir ending in %q: got %q", meta, got)
		}
	}
}

// GH-113: the profile dirs path is as literal as the state dir — a resume by id
// must find a session under it whatever the path's own glob metacharacters.
func TestSessionFileToleratesGlobMetacharactersInTheProfileDirs(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	dirs := filepath.Join(root, "ccm[6]")
	slug := filepath.Join(dirs, "demo", "projects", "one-project")
	if err := os.MkdirAll(slug, 0o755); err != nil {
		t.Fatal(err)
	}
	id := "sess-123"
	if err := os.WriteFile(filepath.Join(slug, id+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{profileDirs: dirs}
	p, ok := l.runtimeEnv().history().sessionFile(id)
	if !ok || filepath.Base(p) != id+".jsonl" {
		t.Fatalf("got %q %v", p, ok)
	}
}

// Launch reads the configured home, never a .claude in the cwd.
func TestLaunchReadsHomeNotTheCwd(t *testing.T) {
	root := t.TempDir()
	acct := filepath.Join(root, "acct")
	cwd := filepath.Join(root, "cwd")
	state := filepath.Join(root, "state")
	for _, d := range []string{
		filepath.Join(acct, ".claude"),
		filepath.Join(cwd, ".claude", "projects", "planted"),
		filepath.Join(state, "profiles", "p1"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(acct, ".claude", "settings.json"), `{"model":"from-account-home"}`)
	write(filepath.Join(cwd, ".claude", "settings.json"), `{"model":"planted-from-cwd"}`)
	write(filepath.Join(cwd, ".claude", "projects", "planted", "sess-138.jsonl"), "{}\n")
	write(filepath.Join(state, "p1.conf"), "type=token\n")

	t.Setenv("HOME", acct)
	t.Setenv("CCMORPH_STATE_DIR", state)
	t.Setenv("CCMORPH_CONTEXT_POLICY", "")
	t.Setenv("_CCMORPH_DIR", "")
	t.Setenv("_CCMORPH_PROFILE_DIRS", "")
	t.Setenv("_CCMORPH_CONTEXT_POLICY", "")
	t.Chdir(cwd)

	l := fromEnv()
	if got := l.verbs().profiles.accountModel("p1"); got != "from-account-home" {
		t.Fatalf("model = %q, want the account home's, not the cwd's", got)
	}
	if _, ok := l.runtimeEnv().history().sessionFile("sess-138"); ok {
		t.Fatal("session found in the cwd's .claude/projects")
	}
	if want := filepath.Join(acct, ".agents", "runtime", "policies", "context.json"); l.env.policy != want {
		t.Fatalf("policy = %q, want %q", l.env.policy, want)
	}
}

// isolatedHomeLaunch gives a secured launch an empty HOME directory, with
// the cwd and profile roots outside it.
func isolatedHomeLaunch(t *testing.T) (cwd string, l *launcher) {
	t.Helper()
	root := t.TempDir()
	acct, cwd, state := filepath.Join(root, "acct"), filepath.Join(root, "cwd"), filepath.Join(root, "state")
	for _, d := range []string{acct, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", acct)
	t.Chdir(cwd)
	return cwd, &launcher{dir: state, profileDirs: filepath.Join(state, "profiles")}
}

// GH-1065: the same raw-$HOME join aimed the plugin index at the cwd, and a
// planted known_marketplaces.json there was rewritten in place — its absolute
// installLocation replaced with the rewrite's own target join, which was
// relative for the same reason. Launch touches no plugin index it was not asked
// to repair, and the one it does repair lives under the account home.
func TestSecureDirsDoesNotRewriteTheCwdPluginIndex(t *testing.T) {
	cwd, l := isolatedHomeLaunch(t)
	plugins := filepath.Join(cwd, ".claude", "plugins")
	if err := os.MkdirAll(filepath.Join(plugins, "marketplaces", "foo"), 0o755); err != nil {
		t.Fatal(err)
	}
	// An absolute installLocation under the profile storage: the shape the
	// repair exists to rewrite, planted where a raw $HOME points with HOME unset.
	index := filepath.Join(plugins, "known_marketplaces.json")
	body := `{"foo":{"installLocation":"` + filepath.ToSlash(filepath.Join(l.profileDirs, "p1", "plugins", "marketplaces", "foo")) + `"}}` + "\n"
	if err := os.WriteFile(index, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if !l.secureDirs(false) {
		t.Fatal("secureDirs failed")
	}
	if got, err := os.ReadFile(index); err != nil || string(got) != body {
		t.Fatalf("the cwd's plugin index was rewritten:\n got %q (%v)\nwant %q", got, err, body)
	}
}

// GH-523: the profile root is spelled once. With HOME unset and no env rung
// handed over, the launcher and the context probe answer the account home's
// .config/ccmorph — one absolute root, never the probe's old /-rooted
// non-answer or a path relative to the cwd. The adapter's leg is pinned in
// adapter, beside the defaultProfileDirs that answers it.
func TestHomeUnsetOneProfileRootForLauncherAndProbe(t *testing.T) {
	for _, k := range []string{"HOME", "CCMORPH_STATE_DIR", "XDG_CONFIG_HOME", "_CCMORPH_DIR", "_CCMORPH_PROFILE_DIRS"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	u, err := user.Current()
	if err != nil {
		t.Skipf("no passwd entry to read the account home from: %v", err)
	}
	want := filepath.Join(u.HomeDir, ".config", "ccmorph")
	l := fromEnv()
	if l.dir != want {
		t.Fatalf("launcher root = %q, want %q", l.dir, want)
	}
	if !filepath.IsAbs(l.dir) {
		t.Fatalf("launcher root %q is relative to the cwd", l.dir)
	}
	// The probe answers through its own spelling: HOME unset again, because
	// the launcher's resolution re-exported the account's (#138).
	os.Unsetenv("HOME")
	if got := paths.ProfileRoot(); got != want {
		t.Fatalf("probe root = %q, want the launcher's %q", got, want)
	}
}

// `claude auth status` must not see any backend key: a Bedrock/Vertex flag or a
// socket redirects the check just like an API key.
func TestClaudeAuthDropsEveryBackendKey(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "leak")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "leak")
	t.Setenv("CLAUDE_SECURESTORAGE_CONFIG_DIR", "leak")
	env := gatewayd.ClaudeAuthCmd(context.Background(), "/tmp/p", "status").Env
	for _, e := range env {
		if strings.HasSuffix(e, "=leak") {
			t.Fatalf("auth status inherited %s", e)
		}
	}
	// add sub reads the email from the profile it just logged into, never the global file.
	if v, _ := wire.EnvGet(env, "CLAUDE_CONFIG_DIR"); v != "/tmp/p" {
		t.Fatalf("auth status must run against the given profile dir")
	}
}

// INTENT promise 8: doctor never hangs. A claude that never answers `auth
// status` (a keychain prompt, a wedged install) must be cut off at the
// deadline and read as "cannot tell", not block the report forever. The stub's
// child keeps the output pipe open, as a real wedged claude's helpers do.
func TestSignInStatusStopsWaitingForAClaudeThatNeverAnswers(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	old := authStatusDeadline
	authStatusDeadline = 100 * time.Millisecond
	t.Cleanup(func() { authStatusDeadline = old })
	l := &launcher{profileDirs: t.TempDir()}
	start := time.Now()
	out, answered := l.doctor().signInStatus("demo")
	if answered || len(out) != 0 {
		t.Fatalf("a claude that never answered read as answered: %q", out)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("signInStatus waited %v for a claude that never answers", took)
	}
}

func TestAPassOffAProviderStopsItsBridge(t *testing.T) {
	t.Parallel()
	// The zsh driver stopped every helper after each pass, so a hop off a
	// provider began with its bridge gone. The Go launcher keeps one process
	// across passes, so the pass itself must stop a bridge it will not use.
	// No pid: stopping removes the rendered config dir and signals nothing.
	fresh := func() (*launcher, string) {
		td := t.TempDir()
		return &launcher{provider: providerState{td: td, active: "codex", port: "1", key: "k"}}, td
	}

	l, td := fresh()
	l.runner().routes.stopForeignBridge("codex", true)
	if _, err := os.Stat(td); err != nil || l.provider.active != "codex" {
		t.Fatalf("staying on the provider must keep its bridge: %v active=%q", err, l.provider.active)
	}

	l, td = fresh()
	l.runner().routes.stopForeignBridge("gw", false)
	if _, err := os.Stat(td); err == nil {
		t.Fatal("a pass off the provider must stop its bridge")
	}
	if l.provider.pid+l.provider.td+l.provider.auth+l.provider.active+l.provider.port+l.provider.key != "" {
		t.Fatalf("the stopped bridge's handle must be cleared: %+v", l)
	}

	l, td = fresh()
	l.runner().routes.stopForeignBridge("other", true)
	if _, err := os.Stat(td); err == nil {
		t.Fatal("switching providers must stop the old bridge first")
	}
}

// routeFixture is a provider profile with what a route needs: a state dir
// holding codex.conf and its auth directory, cliproxyapi on PATH (only its
// presence is asked for), and a stub ccmorph that logs and fakes a
// bridge-start and runs whatever hold the test asks route-hold to take.
type routeFixture struct {
	l     *launcher
	state string
	log   string
}

// coreCopy is this test binary under the name ccmorph: a hard link, or a
// copy where the temp dir is on another volume. Never a symlink: darwin names a
// process after the file a symlink resolves to, so a linked holder would read
// as cli.test, never as the core (#408).
func coreCopy(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	core := filepath.Join(bin, "ccmorph")
	if os.Link(os.Args[0], core) == nil {
		return core
	}
	src, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(core, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	return core
}

// testStateRoot is the throwaway usage-ledger root TestMain pins for this
// test binary (GH-2181): the state guards refuse to serve a turn unless
// paths.StateDir() is exactly testStateRoot/ccmorph.
var testStateRoot string

// TestMain lets a fixture run this test binary as the core: started as
// `<core> util route-hold <users>` with CCMORPH_TEST_HOLD_USERS set
// it runs util's own route-hold, so the process table shows the fixture's
// holder the way it shows the real one (#408).
func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "--internal" && os.Args[2] == "quota" && os.Getenv("CCMORPH_TEST_QUOTA_NO_EXEC") == "1" {
		_, _ = io.WriteString(os.Stderr, "quota unexpectedly spawned the test executable\n")
		os.Exit(99)
	}
	if len(os.Args) > 1 && os.Args[1] == "prelaunch" && os.Getenv("CCMORPH_TEST_PRELAUNCH_MODE") != "" {
		out := os.Getenv("CCMORPH_TEST_PRELAUNCH_OUT")
		switch os.Getenv("CCMORPH_TEST_PRELAUNCH_MODE") {
		case "ok":
			cwd := ""
			if len(os.Args) > 2 {
				cwd = os.Args[2]
			}
			_ = os.WriteFile(out, []byte(os.Args[1]+"|"+cwd+"|"+os.Getenv("CLAUDE_CONFIG_DIR")), 0o600)
			os.Exit(0)
		case "ignore-alrm":
			signal.Ignore(syscall.SIGALRM)
			_ = os.WriteFile(out, []byte(strconv.Itoa(os.Getpid())), 0o600)
			for {
				time.Sleep(time.Hour)
			}
		}
	}
	if os.Getenv("CCMORPH_TEST_HOLD_USERS") != "" && len(os.Args) > 3 && os.Args[1] == "--internal" && os.Args[2] == "util" {
		switch os.Args[3] {
		case "route-hold":
			os.Exit(util.RouteHold(os.Args[4:], os.Stdin, os.Stdout, io.Discard))
		case "bridge-start":
			os.Exit(bridge.NewBridgeStartVerb(adapter.GatewayHooks())(os.Args[4:], os.Stdin, os.Stdout, io.Discard))
		default:
			os.Exit(2)
		}
	}
	// Resolve bundled manifests exactly as an installed binary does.
	lib, err := filepath.Abs("../lib")
	if err != nil {
		panic(err)
	}
	os.Setenv("CCMORPH_LIB_DIR", lib)
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	// Unit tests must not spawn background models.dev HTTP fetches that write
	// into a test's HOME t.TempDir() during RemoveAll cleanup, nor hit live
	// models.dev over the internet when sizing synthetic test listings.
	refreshOwnedPrices = func(string) {}
	os.Setenv("CCMORPH_MODELSDEV_OFFLINE", "1")
	// In-process daemons and shims append usage rows at paths.StateDir():
	// $XDG_STATE_HOME/ccmorph, else ~/.local/state/ccmorph. Neither inherited
	// value is safe: unset, the shim appends to the operator's real ledger;
	// set, a runner's value is indistinguishable from a live root and the same
	// rows land there (GH-2181 and its review). Pin a fresh throwaway root for
	// this binary unconditionally — testStateRoot keeps it, and the state
	// guards refuse to run unless paths.StateDir() is exactly that root. A
	// test that wants another root still sets its own, because its t.Setenv
	// runs after this.
	incomingHome, _ := os.UserHomeDir()
	root, err := privateTempDir(incomingHome, "ccmorph-test-state-")
	if err != nil {
		panic(err)
	}
	testStateRoot = root
	os.Setenv("XDG_STATE_HOME", root)
	// GH-2138: dispatch's secureDirs reads paths.Home() before a fixture's
	// own assertions, so a legacy ~/.claude-profiles link in the operator's
	// home — a refusal that is right for that real home — made every
	// dispatch-style fixture that pinned no HOME die there, on exactly the
	// machines still carrying one. A fresh harness process pins a private
	// home here; a fixture's own t.Setenv("HOME", …) still answers for its
	// test. The pin is one decision per fresh process: a child keeps an
	// inherited HOME only when a helper handed it over on the harness pipe
	// (harnessHomeVouched), never from an environment pair or a file under
	// the incoming home; helpers hand a home down with vouchHome.
	pinnedHome := ""
	pinnedTmp := ""
	if !harnessHomeVouched() {
		os.Unsetenv("CCMORPH_TEST_HOME")
		os.Unsetenv("CCMORPH_TEST_HOME_NONCE")
		// The pin moves a fixture's home, not the compiler's cache: tests
		// that compile (a stub driver, a parity build) inherit this home, and
		// HOME-relative Go resolution following it into an empty tree would
		// rebuild the world, or fail outright where downloads are refused.
		// Resolve the toolchain's own view once, while the operator's home is
		// still readable, and hand those answers down explicitly.
		for _, kv := range goEnvForPin() {
			name, value, _ := strings.Cut(kv, "=")
			os.Setenv(name, value)
		}
		pinnedHome, err = privateTempDir(incomingHome, "ccmorph-home.")
		if err != nil {
			panic(err)
		}
		os.Setenv("HOME", pinnedHome)
		// Pin TMPDIR outside the incoming home too: t.TempDir and child
		// helpers derive scratch from it, and a runner's TMPDIR can sit
		// inside the home this harness shields fixtures from.
		pinnedTmp, err = privateTempDir(incomingHome, "ccmorph-tmp.")
		if err != nil {
			panic(err)
		}
		os.Setenv("TMPDIR", pinnedTmp)
	}
	rc := m.Run()
	removePrivateDir(root)
	if pinnedHome != "" {
		removePrivateDir(pinnedHome)
	}
	if pinnedTmp != "" {
		removePrivateDir(pinnedTmp)
	}
	os.Exit(rc)
}

// The holder is this test binary under the name ccmorph running util's
// route-hold, so its executable and argv are what the real holder's are, and a
// retirement reading the process table can prove the PID is the route's holder
// before it signals it (#408).
func newRouteFixture(t *testing.T) *routeFixture {
	return newRouteFixtureWithHold(t,
		"CCMORPH_TEST_HOLD_USERS=\"$4\" exec '"+coreCopy(t)+"' --internal util route-hold \"$4\"")
}

// TestRouteHoldChild is the working holder the route fixture's stub
// ccmorph runs for `--internal util route-hold`: the test binary re-run, so no test
// depends on an interpreter being installed. It takes the shared lock the real
// holder takes, answers one byte and waits to be signaled. Run on its own it
// does nothing.
func TestRouteHoldChild(t *testing.T) {
	users := os.Getenv("CCMORPH_TEST_HOLD_USERS")
	if users == "" {
		return
	}
	f, err := os.OpenFile(users, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		os.Exit(1)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		os.Exit(1)
	}
	os.Stdout.WriteString("1")
	time.Sleep(24 * time.Hour)
}

// holdSession starts this test binary as a session's route holder (TestRouteHoldChild)
// on users and returns once the hold has landed. The wait carries no literal: a start
// the scheduler starved and a lock delayed behind a stalled disk are the machine's, not
// evidence that the hold failed (#935), and a start sample predicts nothing about the
// delay after it. Its only bound is the test binary's own -timeout, half of what is left
// — the same rule as util's holdProc — so a delayed holder still lands and one that never
// answers ends the test with a verdict before the suite's panic (#998).
func holdSession(t *testing.T, users string) *exec.Cmd {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	session := exec.Command(os.Args[0], "-test.run=^TestRouteHoldChild$")
	session.Env = append(os.Environ(), "CCMORPH_TEST_HOLD_USERS="+users)
	session.Stdout = pw
	if err := session.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	go session.Wait()
	t.Cleanup(func() { session.Process.Kill() })
	defer pr.Close()
	end, ok := t.Deadline()
	now := time.Now()
	if !ok {
		end = now.Add(10 * time.Minute)
	}
	pr.SetReadDeadline(now.Add(end.Sub(now) / 2))
	one := make([]byte, 1)
	if _, err := io.ReadFull(pr, one); err != nil || one[0] != '1' {
		t.Fatalf("the session never took its hold on the bridge: %v %q", err, one)
	}
	return session
}

// TestHoldSessionWaitsOutALateLock is the reviewer's pause-before-flock case for
// the session holder: the users file is held exclusively for a second, so its
// shared lock cannot land before the release. The assertion is causal — the hold
// was taken only after the release — never a wall-clock bound (#998).
func TestHoldSessionWaitsOutALateLock(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), "users")
	f, err := os.OpenFile(users, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(time.Second)
		close(released)
		f.Close()
	}()
	holdSession(t, users)
	select {
	case <-released:
	default:
		t.Fatal("the hold landed while the exclusive lock was held")
	}
}

// newRouteFixtureWithHold builds the fixture with route-hold running hold: the
// working holder takes the shared lock the real one takes and answers one byte.
func newRouteFixtureWithHold(t *testing.T, hold string) *routeFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_PRELAUNCH", "")
	// macOS hands a session a TMPDIR ending in '/'. Every runner gets that
	// shape here, so a stub building paths from $TMPDIR fails in the sandbox
	// as it would under the gate.
	t.Setenv("TMPDIR", t.TempDir()+string(os.PathSeparator))
	state := t.TempDir()
	profiles := filepath.Join(state, "profiles")
	auth := filepath.Join(state, "auth", "codex")
	for _, d := range []string{profiles, auth} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "codex.conf"), []byte("type=provider\nprovider=codex\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	root := t.TempDir()
	libexec := filepath.Join(root, "libexec")
	if err := os.MkdirAll(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	starts := filepath.Join(libexec, "starts")
	// The stub bridge's config dir comes from a clean directory of the test's
	// own, never from $TMPDIR as given: owns() matches the cleaned
	// <tmp>/config.yaml against the bridge's argv, and a '//' from a TMPDIR
	// ending in '/' would make a live, held bridge read as dead.
	bridges := filepath.Clean(t.TempDir())
	body := "#!/bin/sh\n" +
		"case \"$1 $2 $3\" in\n" +
		"'--internal util route-hold')\n" +
		hold + "\n" +
		";;\n" +
		"'--internal util bridge-start')\n" +
		"printf x >> '" + starts + "'\n" +
		"d=\"$(mktemp -d '" + bridges + "/gh300bridge.XXXXXX')\"\n" +
		"ln -s \"$(command -v sleep)\" \"$d/config.yaml\"\n" +
		"\"$d/config.yaml\" 60 >/dev/null 2>&1 &\n" +
		"printf 'PID=%d\\nPORT=4199\\nKEY=stub\\nTMPDIR=%s\\n' \"$!\" \"$d\"\n" +
		";;\n" +
		"*)\n" +
		"printf 'PID=99999\\nPORT=4199\\nKEY=stub\\nTMPDIR=" + libexec + "\\n'\n" +
		";;\n" +
		"esac\n"
	if err := os.WriteFile(coreBin(libexec), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	fx := &routeFixture{
		l:     &launcher{dir: state, profileDirs: profiles, libexec: libexec},
		state: state,
		log:   starts,
	}
	// Backstop: whatever the record names when a test ends must not outlive it.
	t.Cleanup(func() {
		b, err := os.ReadFile(filepath.Join(state, "auth", ".codex.bridge"))
		if err != nil || len(strings.Fields(string(b))) == 0 {
			return
		}
		if n, err := strconv.Atoi(strings.Fields(string(b))[0]); err == nil && n > 0 {
			syscall.Kill(n, syscall.SIGTERM)
		}
	})
	return fx
}

// freshLauncher is another process's launcher over the same state: a session or
// a second route, with holds of its own.
func (fx *routeFixture) freshLauncher() *launcher {
	return &launcher{dir: fx.l.dir, profileDirs: fx.l.profileDirs, libexec: fx.l.libexec}
}

// holdUsers takes the shared lock on the bridge a session holds, without a
// bridge of its own; release ends it.
func (fx *routeFixture) holdUsers(t *testing.T) (release func()) {
	t.Helper()
	users, err := os.OpenFile(filepath.Join(fx.state, "auth", ".codex.bridge.users"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(users.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	return func() {
		syscall.Flock(int(users.Fd()), syscall.LOCK_UN)
		users.Close()
	}
}

// bridgeStarts is how many bridge-starts the stub core ran.
func (fx *routeFixture) bridgeStarts() int {
	b, _ := os.ReadFile(fx.log)
	return strings.Count(string(b), "x")
}

// sessionBridge starts the shared bridge a live session of the profile holds:
// a sleeper whose argv names its rendered config, as cliproxyapi's -config
// does, recorded in the handle a session would find. release ends that hold.
func (fx *routeFixture) sessionBridge(t *testing.T) (pid int, handle string, release func()) {
	t.Helper()
	tmp := t.TempDir()
	cmd := exec.Command("sleep", "60")
	cmd.Args[0] = filepath.Join(tmp, "config.yaml")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	auth := filepath.Join(fx.state, "auth", "codex")
	record := filepath.Join(fx.state, "auth", ".codex.bridge")
	if err := os.WriteFile(record, []byte(strconv.Itoa(cmd.Process.Pid)+" 4100 skey "+tmp), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := os.OpenFile(filepath.Join(fx.state, "auth", ".codex.bridge.users"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(users.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid,
		"provider|" + strconv.Itoa(cmd.Process.Pid) + "|" + tmp + "|" + auth,
		func() {
			syscall.Flock(int(users.Fd()), syscall.LOCK_UN)
			users.Close()
		}
}

// captureStdout runs f with os.Stdout swapped for a pipe and returns what it
// printed, with f's exit status.
func captureStdout(t *testing.T, f func() int) (string, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	rc := f()
	os.Stdout = old
	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), rc
}

// handleOf is the CCMORPH_ROUTE_HANDLE line a route env printed.
func handleOf(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "CCMORPH_ROUTE_HANDLE="); ok {
			return v
		}
	}
	return ""
}

// holderOf is the holder pid that handle names — the process owning the route's
// use of the bridge — "" when the handle names none.
func holderOf(out string) string {
	if parts := strings.Split(handleOf(out), "|"); len(parts) >= 5 {
		return parts[4]
	}
	return ""
}

// stopHolder ends a holder a route env spawned, so a test that does not retire
// its route leaves nothing behind.
func stopHolder(holder string) {
	if n, err := strconv.Atoi(holder); err == nil && n > 0 {
		syscall.Kill(n, syscall.SIGTERM)
	}
}

// probePID is the pid a test is about to probe with signal 0, failed on the
// test when the text names none: strconv.Atoi answers 0 for a value it cannot
// parse, and syscall.Kill(0, 0) answers nil for the caller's whole process
// group, so an unguarded parse silently passes every liveness assertion that
// follows it (#1955).
func probePID(t *testing.T, text, want string) int {
	t.Helper()
	n, err := strconv.Atoi(text)
	if err != nil || n <= 0 {
		t.Fatalf("%s: no positive pid in %q", want, text)
	}
	return n
}

// TestARouteFixtureBackstopNeverSignalsTheGroup is the route fixture's backstop
// cleanup under a corrupt bridge record. The test binary re-runs itself in its
// own process group and leaves the record naming the fixed pid 0 — the mode
// selector names the mode, never a pid, so no run can signal a process it does
// not own; the cleanup's exit is the verdict: Kill(0, SIGTERM) signals every
// process in the group, so the child dies of it, while a guarded cleanup skips
// the pid the record cannot name and the child exits clean (#1955).
func TestARouteFixtureBackstopNeverSignalsTheGroup(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_BACKSTOP_CHILD") != "" {
		fx := newRouteFixture(t)
		record := filepath.Join(fx.state, "auth", ".codex.bridge")
		if err := os.WriteFile(record, []byte("0 4199 stubkey /nonexistent\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return // the fixture's backstop cleanup now reads this corrupt record
	}
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestARouteFixtureBackstopNeverSignalsTheGroup$")
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_BACKSTOP_CHILD=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // a group kill must stay inside the child
	if end, ok := t.Deadline(); ok {
		cmd.WaitDelay = time.Until(end) / 2 // the child answers in its own right; this only bounds the wait, like holdSession's (#998)
	}
	out, err := cmd.CombinedOutput()
	if err == nil {
		if !strings.Contains(string(out), "PASS") {
			t.Fatalf("the backstop child never reported PASS: %s", out)
		}
		return
	}
	if ee, ok := err.(*exec.ExitError); ok {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			t.Fatalf("the fixture's backstop signalled its whole process group (the child died of %v) over a record naming pid 0; it must signal only a positive pid: %s", ws.Signal(), out)
		}
	}
	t.Fatalf("the backstop child failed: %v\n%s", err, out)
}

// TestAPIDProbeRefusesTextThatNamesNoPid keeps probePID honest. The test binary
// re-run feeds it one text per child: junk must fail the child with the probe's
// own verdict — never return 0, whose probe Kill(0, 0) answers nil for, the
// false-pass #1955 silently asserted through — and a live pid must pass through
// unchanged so the assertion that follows still probes a real process.
func TestAPIDProbeRefusesTextThatNamesNoPid(t *testing.T) {
	if text, ok := os.LookupEnv("CCMORPH_TEST_PROBE_PID"); ok {
		n := probePID(t, text, "the route's handle must name its holder's pid")
		os.Stdout.WriteString("PROBE-RETURNED " + strconv.Itoa(n) + "\n")
		return
	}
	t.Parallel()
	run := func(t *testing.T, text string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestAPIDProbeRefusesTextThatNamesNoPid$")
		cmd.Env = append(os.Environ(), "CCMORPH_TEST_PROBE_PID="+text)
		if end, ok := t.Deadline(); ok {
			cmd.WaitDelay = time.Until(end) / 2 // bound the wait like holdSession's, never predict it (#998)
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	for _, junk := range []string{"abc", "0", "-5", ""} {
		if out, err := run(t, junk); err == nil || strings.Contains(out, "PROBE-RETURNED") {
			t.Fatalf("probePID(%q) returned a pid its caller would probe as Kill(0, 0) instead of failing the test: err=%v out=%s", junk, err, out)
		} else if !strings.Contains(out, "no positive pid in") {
			t.Fatalf("probePID(%q) must fail the test with its own verdict: %s", junk, out)
		}
	}
	live := strconv.Itoa(os.Getpid())
	if out, err := run(t, live); err != nil || !strings.Contains(out, "PROBE-RETURNED "+live+"\n") {
		t.Fatalf("probePID(%q) must return the live pid unchanged: err=%v out=%s", live, err, out)
	}
}

// A route env for a provider profile runs on the profile's one shared bridge.
// It used to start a private one beside it, and two bridges on one auth
// directory spend the same single-use refresh token twice, signing the profile
// out (#300).
func TestARouteEnvForAProviderRunsOnTheSharedBridge(t *testing.T) {
	t.Run("beside a session's shared bridge", func(t *testing.T) {
		fx := newRouteFixture(t)
		pid, handle, release := fx.sessionBridge(t)
		defer release()
		out, rc := captureStdout(t, func() int { return fx.l.controller().routeEnv([]string{"codex"}) })
		if rc != 0 {
			t.Fatalf("route env refused: rc=%d out=%q", rc, out)
		}
		if n := fx.bridgeStarts(); n != 0 {
			t.Fatalf("a route env beside the shared bridge started %d private bridge(s)", n)
		}
		if !strings.Contains(out, "CCMORPH_ROUTE_HANDLE="+handle) {
			t.Fatalf("the route must hand back the shared bridge's handle %q: %q", handle, out)
		}
		if !strings.Contains(out, "ANTHROPIC_BASE_URL=http://127.0.0.1:4100") || !strings.Contains(out, "ANTHROPIC_API_KEY=skey") {
			t.Fatalf("the route must point at the shared bridge: %q", out)
		}
		if syscall.Kill(pid, 0) != nil {
			t.Fatal("the shared bridge must keep running for the route")
		}
		if h := holderOf(out); h == "" {
			t.Fatalf("the route must own its use of the shared bridge through a holder: %q", out)
		} else {
			t.Cleanup(func() { stopHolder(h) })
		}
	})
	t.Run("with nothing running", func(t *testing.T) {
		fx := newRouteFixture(t)
		out, rc := captureStdout(t, func() int { return fx.l.controller().routeEnv([]string{"codex"}) })
		if rc != 0 {
			t.Fatalf("route env refused: rc=%d out=%q", rc, out)
		}
		if n := fx.bridgeStarts(); n != 1 {
			t.Fatalf("a route env with nothing running must start one bridge, started %d", n)
		}
		record := filepath.Join(fx.state, "auth", ".codex.bridge")
		b, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("the bridge a route starts must be the recorded shared one: %v", err)
		}
		if !strings.Contains(out, "CCMORPH_ROUTE_HANDLE=provider|"+strings.Fields(string(b))[0]+"|") {
			t.Fatalf("the handle must name the recorded bridge: %q vs record %q", out, b)
		}
		if h := holderOf(out); h == "" {
			t.Fatalf("the route must own its use of the shared bridge through a holder: %q", out)
		} else {
			t.Cleanup(func() { stopHolder(h) })
		}
	})
}

// A session ending leaves the bridge a route uses running: the route's hold —
// a holder process that lives until the route retires — owns the bridge with
// the sessions, so the last session out cannot stop it under a live route
// (#300). Before the hold, that release stopped the shared bridge the route
// ran on.
func TestASessionEndingLeavesABridgeARouteUsesRunning(t *testing.T) {
	fx := newRouteFixture(t)
	out, rc := captureStdout(t, func() int { return fx.l.controller().routeEnv([]string{"codex"}) })
	if rc != 0 {
		t.Fatalf("route env refused: rc=%d out=%q", rc, out)
	}
	holder := holderOf(out)
	t.Cleanup(func() { stopHolder(holder) })
	if n := fx.bridgeStarts(); n != 1 {
		t.Fatalf("the route must start the one shared bridge, started %d", n)
	}
	record := filepath.Join(fx.state, "auth", ".codex.bridge")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the bridge a route starts must be recorded: %v", err)
	}
	bridgePID := probePID(t, strings.Fields(string(before))[0], "the bridge record must name the bridge's pid")
	// A session of the profile joins the bridge the route started, then ends.
	s := fx.freshLauncher()
	if !s.runner().routes.providerStart("codex") {
		t.Fatal("the session must join the shared bridge")
	}
	if n := fx.bridgeStarts(); n != 1 {
		t.Fatalf("the session must join, not replace, the route's bridge; %d started", n)
	}
	fx.l.runner().routes.providerStop() // the route env process ends with its print
	if syscall.Kill(bridgePID, 0) != nil {
		t.Fatal("the route env process ending must not stop the bridge the route uses")
	}
	s.runner().routes.providerStop()
	if syscall.Kill(bridgePID, 0) != nil {
		t.Fatal("a session ending must not stop the bridge a live route uses")
	}
	if after, err := os.ReadFile(record); err != nil || string(after) != string(before) {
		t.Fatalf("the route's bridge and its record must outlive the session: %q err=%v", after, err)
	}
	if holder == "" {
		t.Fatalf("the route must own its use of the shared bridge through a holder: %q", out)
	}
	// With the route itself gone, its retirement owns the stop.
	if rc := fx.freshLauncher().controller().routeStop([]string{handleOf(out)}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(bridgePID, 0) == nil {
		t.Fatal("once nothing uses it, retiring the route must stop the bridge")
	}
	if _, err := os.Stat(record); err == nil {
		t.Fatal("the handle must be removed with the bridge")
	}
}

// One of two routes retiring leaves the bridge the other uses running: each
// route owns its own hold, so the first retirement must not stop the bridge
// under the second (#300).
func TestOneOfTwoRoutesRetiringLeavesTheOthersBridgeRunning(t *testing.T) {
	fx := newRouteFixture(t)
	out1, rc := captureStdout(t, func() int { return fx.l.controller().routeEnv([]string{"codex"}) })
	if rc != 0 {
		t.Fatalf("route env refused: rc=%d out=%q", rc, out1)
	}
	holder1 := holderOf(out1)
	// A session of the profile uses the bridge while the second route is built,
	// then leaves: both routes, and the bridge, outlive it.
	release := fx.holdUsers(t)
	r2 := fx.freshLauncher()
	out2, rc := captureStdout(t, func() int { return r2.controller().routeEnv([]string{"codex"}) })
	if rc != 0 {
		t.Fatalf("route env refused: rc=%d out=%q", rc, out2)
	}
	holder2 := holderOf(out2)
	t.Cleanup(func() { stopHolder(holder1); stopHolder(holder2) })
	if n := fx.bridgeStarts(); n != 1 {
		t.Fatalf("two routes must share one bridge; %d started", n)
	}
	record := filepath.Join(fx.state, "auth", ".codex.bridge")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the shared bridge must be recorded: %v", err)
	}
	bridgePID := probePID(t, strings.Fields(string(before))[0], "the bridge record must name the bridge's pid")
	fx.l.runner().routes.providerStop() // each route env process ends with its print
	r2.runner().routes.providerStop()
	release() // the session leaves
	if rc := fx.freshLauncher().controller().routeStop([]string{handleOf(out1)}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(bridgePID, 0) != nil {
		t.Fatal("one route retiring must not stop the bridge the other still uses")
	}
	if after, err := os.ReadFile(record); err != nil || string(after) != string(before) {
		t.Fatalf("the surviving route's bridge and record must stay: %q err=%v", after, err)
	}
	if holder1 == "" || holder2 == "" || holder2 == holder1 {
		t.Fatalf("each route must own its own hold: %q vs %q", out1, out2)
	}
	if rc := fx.freshLauncher().controller().routeStop([]string{handleOf(out2)}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(bridgePID, 0) == nil {
		t.Fatal("once no route uses it, retiring the last one must stop the bridge")
	}
	if _, err := os.Stat(record); err == nil {
		t.Fatal("the handle must be removed with the bridge")
	}
}

// Retiring a route whose bridge was replaced keeps the replacement: the handle
// names a bridge that is gone and the record now names a newer one, so removing
// it would leave that bridge unrecorded and let the next acquire start a second
// bridge beside it on the same auth directory (#300).
func TestRetiringARouteWhoseBridgeWasReplacedKeepsTheReplacement(t *testing.T) {
	fx := newRouteFixture(t)
	pid, _, release := fx.sessionBridge(t)
	release() // the bridge is recorded and running, but nothing holds it
	record := filepath.Join(fx.state, "auth", ".codex.bridge")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	stale := "provider|777777|/gh300-replaced|" + filepath.Join(fx.state, "auth", "codex")
	if rc := (&launcher{}).controller().routeStop([]string{stale}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("retiring a replaced route must not stop the replacement bridge")
	}
	if after, err := os.ReadFile(record); err != nil || string(after) != string(before) {
		t.Fatalf("the replacement's record must survive the stale handle's retirement: %q err=%v", after, err)
	}
}

// A route whose hold on the bridge never lands is refused with a plain reason
// and leaves nothing behind: running it unprotected would hand the route a
// bridge any session's exit could stop (#300, INTENT promise 8).
func TestARouteWhoseHoldNeverLandsIsRefused(t *testing.T) {
	fx := newRouteFixtureWithHold(t, "printf '0\\n'")
	out, rc := captureStdout(t, func() int { return fx.l.controller().routeEnv([]string{"codex"}) })
	if rc == 0 {
		t.Fatalf("a route whose hold never lands must be refused: %q", out)
	}
	if strings.Contains(out, "CCMORPH_ROUTE_HANDLE=") {
		t.Fatalf("a refused route must hand back no handle: %q", out)
	}
	if n := fx.bridgeStarts(); n != 1 {
		t.Fatalf("the refused route still started its bridge first, started %d", n)
	}
	if _, err := os.Stat(filepath.Join(fx.state, "auth", ".codex.bridge")); err == nil {
		t.Fatal("a refused route must leave no bridge recorded")
	}
}

// TestRouteEnvChild is the separate _route_env process
// TestARouteEnvsCapturedOutputEndsWhenItExits captures: the test binary re-run
// into it. Run on its own it does nothing.
func TestRouteEnvChild(t *testing.T) {
	t.Parallel()
	state := os.Getenv("CCMORPH_TEST_ROUTE_ENV_STATE")
	if state == "" {
		return
	}
	l := &launcher{dir: state, profileDirs: filepath.Join(state, "profiles"), libexec: os.Getenv("CCMORPH_TEST_ROUTE_ENV_LIBEXEC")}
	os.Exit(l.controller().routeEnv([]string{"codex"}))
}

// A caller that captures _route_env's output — Remote Control's
// subprocess.run(capture_output=True), probe's runZsh — sees it end when the
// env process exits. The holder outlives that process by design, so it must
// keep none of the caller's streams: holding the inherited stderr left Remote
// Control waiting out its 180-second timeout, and probe its WaitDelay, on a
// route already built, whose retirement is registered only after the capture
// returns (#300).
func TestARouteEnvsCapturedOutputEndsWhenItExits(t *testing.T) {
	fx := newRouteFixture(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRouteEnvChild$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_TEST_ROUTE_ENV_STATE="+fx.state,
		"CCMORPH_TEST_ROUTE_ENV_LIBEXEC="+fx.l.libexec)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.WaitDelay = 3 * time.Second
	err := cmd.Run()
	h := holderOf(out.String())
	t.Cleanup(func() { stopHolder(h) })
	if errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("the route env exited, but a process it left running kept its caller's capture open: holder %q, stdout %q", h, out.String())
	}
	if err != nil {
		t.Fatalf("route env failed: %v stdout=%q stderr=%q", err, out.String(), errb.String())
	}
	if h == "" {
		t.Fatalf("the route must own its use of the shared bridge through a holder: %q", out.String())
	}
	if n := probePID(t, h, "the route's handle must name its holder's pid"); syscall.Kill(n, 0) != nil {
		t.Fatal("the holder must outlive the env process: only _route_stop ends the route's hold")
	}
	users, err := os.OpenFile(filepath.Join(fx.state, "auth", ".codex.bridge.users"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer users.Close()
	if syscall.Flock(int(users.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Fatal("the route's hold on the bridge must outlive the env process")
	}
}

// Retiring a route leaves the shared bridge a session still uses running: only
// the last user out — a session, or a route whose hold has died with its
// holder — owns the stop (#300).
func TestRetiringARouteLeavesABridgeASessionUsesRunning(t *testing.T) {
	fx := newRouteFixture(t)
	pid, handle, release := fx.sessionBridge(t)
	record := filepath.Join(fx.state, "auth", ".codex.bridge")
	if rc := (&launcher{}).controller().routeStop([]string{handle}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("retiring a route must not stop a bridge a session still uses")
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatal("retiring a route must leave the handle a later session joins")
	}
	release()
	if rc := (&launcher{}).controller().routeStop([]string{handle}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("once no session uses it, retiring the route must stop the bridge")
	}
	if _, err := os.Stat(record); err == nil {
		t.Fatal("the handle must be removed with the bridge")
	}
}

// A route's handle names its holder by number alone. When the system has
// reused that number for a session of the profile, retirement must read the
// process table before it signals, or it ends the session's hold and stops
// the bridge under it (#408).
func TestRetiringARouteWhoseHolderPidWasReusedLeavesTheSessionsBridge(t *testing.T) {
	fx := newRouteFixture(t)
	pid, handle, release := fx.sessionBridge(t)
	release() // only the session below holds the bridge now
	users := filepath.Join(fx.state, "auth", ".codex.bridge.users")
	session := holdSession(t, users)
	record := filepath.Join(fx.state, "auth", ".codex.bridge")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if rc := (&launcher{}).controller().routeStop([]string{handle + "|" + strconv.Itoa(session.Process.Pid)}); rc != 0 {
		t.Fatalf("route stop failed: rc=%d", rc)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("retiring a route must not stop a bridge a session still uses")
	}
	if after, err := os.ReadFile(record); err != nil || string(after) != string(before) {
		t.Fatalf("the record must stay for the session's bridge: %v %q", err, after)
	}
	if syscall.Kill(session.Process.Pid, 0) != nil {
		t.Fatal("retiring a route must never signal a PID that does not run its hold")
	}
}

// The usage hook is the transcript reader a launch installs through settings:
// it changes no network path, so it covers sub, token and provider profiles
// alike, and never touches an API-key or direct one. Building it must not start
// the models.dev refresh: that belongs to the launch, and a unit test that took
// this path would reach the network and leave a temp home behind.
func TestUsageHookCoversSubTokenAndProvider(t *testing.T) {
	refreshed := 0
	prev := refreshOwnedPrices
	refreshOwnedPrices = func(string) { refreshed++ }
	t.Cleanup(func() { refreshOwnedPrices = prev })
	// The machine's shape is pinned, never guessed: the install lives in this
	// test's config root, with no brew prefix in the env (#987).
	cfg := filepath.Join(t.TempDir(), "xdg")
	t.Setenv("XDG_CONFIG_HOME", cfg)
	t.Setenv("HOMEBREW_PREFIX", "")
	core := filepath.Join(cfg, "ccmorph", "bin", "ccmorph")
	if err := os.MkdirAll(filepath.Dir(core), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &launcher{libexec: "/opt/cc/libexec", profileDirs: "/p"}
	cases := []struct{ name, typ, route, wantPricing string }{
		{"sub", "sub", "", "anthropic"},
		{"token", "token", "", "anthropic"},
		{"codex", "provider", "", "any"},
		{"other", "sub", "direct", ""},
		{"api", "apikey", "", ""},
		{"api", "apikey", "direct", ""},
	}
	for _, c := range cases {
		hook := l.runner().usageHookFor(c.name, c.typ, c.route)
		if c.wantPricing == "" {
			if hook != "" {
				t.Fatalf("%s/%s/%s: no hook expected, got %q", c.name, c.typ, c.route, hook)
			}
			continue
		}
		want := core + " --internal usage-row --profile " + c.name + " --pricing " + c.wantPricing
		if hook != want {
			t.Fatalf("%s/%s: hook = %q, want %q", c.name, c.typ, hook, want)
		}
	}
	if refreshed != 0 {
		t.Fatalf("building a usage hook started %d price refreshes", refreshed)
	}
}

// #287: under Homebrew the running binary sits in the versioned Cellar dir,
// which a `brew upgrade` moves and a `brew cleanup` deletes, so a hook that
// names a file under it dies with the version that wrote it. The hook names
// the stable opt/ccmorph path brew keeps pointed at the current version
// instead; only a Cellar-shaped path that is not a brew install (no opt link,
// so no core behind it) keeps naming the binary that wrote it.
func TestUsageHookUnderACellarPathNamesTheStableOptPath(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cellarRoot := filepath.Join(home, "Cellar", "ccmorph", "0.5.7", "libexec")
	cellar := filepath.Join(cellarRoot, "libexec")
	cellarBin := filepath.Join(cellarRoot, "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cellarBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cellarBin, "ccmorph"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	opt := filepath.Join(home, "opt", "ccmorph")
	if err := os.MkdirAll(filepath.Dir(opt), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "Cellar", "ccmorph", "0.5.7"), opt); err != nil {
		t.Fatal(err)
	}
	l := &launcher{libexec: cellar, profileDirs: "/p"}
	want := filepath.Join(opt, "libexec", "bin", "ccmorph") +
		" --internal usage-row --profile sub --pricing anthropic"
	if hook := l.runner().usageHookFor("sub", "sub", ""); hook != want {
		t.Fatalf("hook = %q, want %q", hook, want)
	}
	// A Cellar-shaped path with no stable link behind it is not a brew
	// install: the hook keeps naming the binary that wrote it.
	if err := os.Remove(opt); err != nil {
		t.Fatal(err)
	}
	want = filepath.Join(cellarBin, "ccmorph") + " --internal usage-row --profile sub --pricing anthropic"
	if hook := l.runner().usageHookFor("sub", "sub", ""); hook != want {
		t.Fatalf("without the opt link, hook = %q, want %q", hook, want)
	}
}

// #987: a worktree-built launch froze its own libexec into the profile's live
// hooks, and once the worktree was gone every hook in that profile ran a
// missing file. The hook names the install's core instead — the path that
// outlives any one build — and with no install on the machine at all the
// launch writes no path of its own: a profile that already carries a hook
// keeps it, and one with none gets none. #287's cellar answers above are
// unchanged.
func TestUsageHookFromABuildOutsideTheInstall(t *testing.T) {
	worktree := filepath.Join(t.TempDir(), ".claude", "worktrees", "agent-a037", "libexec")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	installCore := func(root string) {
		if err := os.MkdirAll(filepath.Join(root, "libexec"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "bin", "ccmorph"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("a config-dir install is named, not the build", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "xdg")
		t.Setenv("XDG_CONFIG_HOME", cfg)
		t.Setenv("HOMEBREW_PREFIX", "")
		installedRoot := filepath.Join(cfg, "ccmorph")
		installCore(installedRoot)
		l := &launcher{libexec: worktree, profileDirs: "/p"}
		want := filepath.Join(installedRoot, "bin", "ccmorph") + " --internal usage-row --profile sub --pricing anthropic"
		if hook := l.runner().usageHookFor("sub", "sub", ""); hook != want {
			t.Fatalf("hook = %q, want the installed core %q", hook, want)
		}
	})

	t.Run("a brew install names its stable opt keg", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "empty"))
		// The keg is found through $HOMEBREW_PREFIX, the way brew's own
		// shellenv names it; no prefix is ever hardcoded.
		prefix := t.TempDir()
		t.Setenv("HOMEBREW_PREFIX", prefix)
		installedRoot := filepath.Join(prefix, "opt", "ccmorph", "libexec")
		installCore(installedRoot)
		l := &launcher{libexec: worktree, profileDirs: "/p"}
		want := filepath.Join(installedRoot, "bin", "ccmorph") + " --internal usage-row --profile sub --pricing anthropic"
		if hook := l.runner().usageHookFor("sub", "sub", ""); hook != want {
			t.Fatalf("hook = %q, want brew's stable core %q", hook, want)
		}
	})

	t.Run("no install on the machine keeps the profile's own hook", func(t *testing.T) {
		dirs := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dirs, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		keep := "/gone/build/bin/ccmorph --internal usage-row --profile sub --pricing anthropic"
		settings := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + keep + `"}]}]}}`
		if err := os.WriteFile(filepath.Join(dirs, "sub", "settings.json"), []byte(settings), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "empty"))
		t.Setenv("HOMEBREW_PREFIX", "")
		l := &launcher{libexec: worktree, profileDirs: dirs}
		if hook := l.runner().usageHookFor("sub", "sub", ""); hook != keep {
			t.Fatalf("hook = %q, want the profile's own hook %q untouched", hook, keep)
		}
		// A profile carrying no hook gets none: with no install anywhere
		// there is no durable core to name, and this build's own path is
		// exactly what a live profile must never freeze (#987).
		l.profileDirs = t.TempDir()
		if hook := l.runner().usageHookFor("sub", "sub", ""); hook != "" {
			t.Fatalf("hook = %q, want no hook rather than this build's path", hook)
		}
	})

	t.Run("a launch from the install names its own path", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "xdg")
		t.Setenv("XDG_CONFIG_HOME", cfg)
		t.Setenv("HOMEBREW_PREFIX", "")
		installedRoot := filepath.Join(cfg, "ccmorph")
		installCore(installedRoot)
		l := &launcher{libexec: filepath.Join(installedRoot, "libexec"), profileDirs: "/p"}
		want := filepath.Join(installedRoot, "bin", "ccmorph") + " --internal usage-row --profile sub --pricing anthropic"
		if hook := l.runner().usageHookFor("sub", "sub", ""); hook != want {
			t.Fatalf("hook = %q, want the launch's own path %q", hook, want)
		}
	})
}

func TestSettingsArgvCarriesTheHookOnlyWhenOneIsSet(t *testing.T) {
	t.Parallel()
	l := &launcher{profileDirs: "/p", env: envCfg{mapping: []string{"ANTHROPIC_AUTH_TOKEN"}}}
	if got := l.runner().settingsArgv("materialize", "sub"); slices.Contains(got, "--usage-hook=") {
		t.Fatalf("a launch without a hook carried one: %v", got)
	}
	l.provider.usageHook = "ccmorph --internal usage-row --profile sub --pricing anthropic"
	got := l.runner().settingsArgv("materialize", "sub")
	want := "--usage-hook=" + l.provider.usageHook
	if !slices.Contains(got, want) {
		t.Fatalf("argv = %v, want %q", got, want)
	}
	if !slices.Contains(got, "--mapping=ANTHROPIC_AUTH_TOKEN") {
		t.Fatalf("argv lost the mapping: %v", got)
	}
}

// #205: a launch that cannot take its profile's live lock (a stuck exclusive
// holder outlasted the wait) discarded the nil HoldLive returned and started
// claude with no lock while the other launch's merge was still in flight. It
// now refuses to start, and says why. #217 kept this on the paths that start
// claude only: setupDir's other callers no longer refuse.
func TestSetupDirRefusesALaunchWithoutItsLiveLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	l := &launcher{profileDirs: profiles}
	if l.runner().setupDir("p", "apikey", liveRefuse) {
		t.Fatal("a launch that could not take its live lock must not start claude")
	}
	if _, err := os.Stat(filepath.Join(profiles, "p")); !os.IsNotExist(err) {
		t.Fatalf("a refused launch must not provision the profile either: %v", err)
	}
}

// #258: seeding rewrites the profile's .claude.json under its live lock taken
// exclusively, and a failed upgrade can leave the launch holding nothing (Linux
// drops the shared lock first). Claude must not start in that window — the same
// re-check setup does after a merge (#185, #205): the answers wait, and a launch
// that cannot take its live lock again refuses to start.
func TestPersonAnswersRequiresTheLiveLockBeforeClaudeStarts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	l := &launcher{profileDirs: profiles}
	saved := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	ok := (profileSetup{env: l.runtimeEnv()}).personAnswers("p", false)
	w.Close()
	os.Stderr = saved
	note, _ := io.ReadAll(r)
	if ok {
		t.Fatal("a launch that could not take its live lock must not start claude")
	}
	if len(note) == 0 {
		t.Fatal("the refusal must name what blocks the session")
	}
}

// #217: the refusal #205 wired into setupDir ran in every caller, so `use`
// failed over a lock it never needed and `add` rolled back the profile it had
// just written. The verbs that start no session proceed under a lock they
// cannot take: silently for `use`, which only sets state, and naming the real
// cause for `add`, whose profile must survive a stuck holder or a lock file
// that cannot be made.
func TestSetupDirProceedsForVerbsThatStartNoSession(t *testing.T) {
	for _, tc := range []struct {
		policy   livePolicy
		wantNote bool
	}{
		{liveSilent, false},
		{liveNote, true},
	} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		profiles := filepath.Join(home, ".config/ccmorph/profiles")
		lock := paths.LiveLockPath(profiles, "p")
		if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
			t.Fatal(err)
		}
		holder, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		l := &launcher{profileDirs: profiles}
		saved := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		ok := l.runner().setupDir("p", "apikey", tc.policy)
		w.Close()
		os.Stderr = saved
		noteBytes, _ := io.ReadAll(r)
		holder.Close()
		if !ok {
			t.Fatalf("policy %d: a verb that starts no session must proceed without the lock", tc.policy)
		}
		note := string(noteBytes)
		if tc.wantNote && note == "" {
			t.Fatalf("policy %d: the cause must be named, not passed silently", tc.policy)
		}
		if !tc.wantNote && note != "" {
			t.Fatalf("policy %d: a verb that only sets state must say nothing: %q", tc.policy, note)
		}
		if fi, err := os.Stat(filepath.Join(profiles, "p")); err != nil || !fi.IsDir() {
			t.Fatalf("policy %d: the profile must be provisioned, not refused: %v", tc.policy, err)
		}
	}
}

// cliBlockLiveLock blocks the live lock without obstructing the writer lock.
func cliBlockLiveLock(t *testing.T, profiles string) string {
	t.Helper()
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	return lock
}

// setupDirStderr runs setupDir with stderr captured.
func setupDirStderr(t *testing.T, l *launcher, name, typ string, policy livePolicy) (bool, string) {
	t.Helper()
	saved := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	ok := l.runner().setupDir(name, typ, policy)
	w.Close()
	os.Stderr = saved
	b, _ := io.ReadAll(r)
	return ok, string(b)
}

// GH-938, #217: when the live lock cannot be made, `use` and `add` still go on,
// but the auth files the lock covers are left as they are, and the launch that
// can make the lock scopes them before any session starts.
func TestSetupDirLeavesTheAuthFilesToALaunchWhenTheLiveLockCannotBeMade(t *testing.T) {
	const claudeSeed = `{"oauthAccount":{"emailAddress":"someone@example"}}`
	for _, tc := range []struct {
		name     string
		policy   livePolicy
		wantNote bool
	}{
		{"use", liveSilent, false},
		{"add", liveNote, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			profiles := filepath.Join(home, ".config/ccmorph/profiles")
			dir := filepath.Join(profiles, "p")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			claudeJSON := filepath.Join(dir, ".claude.json")
			if err := os.WriteFile(claudeJSON, []byte(claudeSeed), 0o600); err != nil {
				t.Fatal(err)
			}
			blocker := cliBlockLiveLock(t, profiles)
			t.Cleanup(func() { store.ReleaseLive(profiles, "p") })

			ok, note := setupDirStderr(t, &launcher{profileDirs: profiles}, "p", "apikey", tc.policy)
			if !ok {
				t.Fatalf("%s must go on when the live lock cannot be made: %q", tc.name, note)
			}
			if got, _ := os.ReadFile(claudeJSON); string(got) != claudeSeed {
				t.Fatalf(".claude.json was rewritten without the live lock: %s", got)
			}
			if _, err := os.Lstat(filepath.Join(dir, "config.json")); !os.IsNotExist(err) {
				t.Fatalf("config.json was written without the live lock (err %v)", err)
			}
			if strings.Contains(note, "profile setup failed") {
				t.Fatalf("%s must not report a failed setup: %q", tc.name, note)
			}
			if tc.wantNote {
				if !strings.Contains(note, "could not be created") || strings.Contains(note, "another launch") {
					t.Fatalf("add must name the lock it could not make: %q", note)
				}
			} else if note != "" {
				t.Fatalf("use must say nothing: %q", note)
			}

			if err := os.Remove(blocker); err != nil {
				t.Fatal(err)
			}
			if !(&launcher{profileDirs: profiles}).runner().setupDir("p", "apikey", liveRefuse) {
				t.Fatal("a launch that can make the lock must start")
			}
			if got, _ := os.ReadFile(claudeJSON); strings.Contains(string(got), "oauthAccount") {
				t.Fatalf("the launch did not scope .claude.json: %s", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
				t.Fatalf("the launch did not provision config.json: %v", err)
			}
		})
	}
}

// GH-938: the skip that lets `use` and `add` go on without the lock covers the
// write alone; an invalid auth file is refused as before.
func TestSetupDirStillRefusesAnInvalidAuthFileWhenTheLiveLockCannotBeMade(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy livePolicy
	}{
		{"use", liveSilent},
		{"add", liveNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			profiles := filepath.Join(home, ".config/ccmorph/profiles")
			dir := filepath.Join(profiles, "p")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(home, "elsewhere.json")
			if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, ".claude.json")); err != nil {
				t.Fatal(err)
			}
			cliBlockLiveLock(t, profiles)
			t.Cleanup(func() { store.ReleaseLive(profiles, "p") })

			ok, note := setupDirStderr(t, &launcher{profileDirs: profiles}, "p", "apikey", tc.policy)
			if ok {
				t.Fatalf("%s must refuse a symlinked .claude.json: %q", tc.name, note)
			}
			if !strings.Contains(note, "profile setup failed for 'p'") || !strings.Contains(note, "symbolic links are not allowed") {
				t.Fatalf("the refusal must name the file and the failed setup: %q", note)
			}
			if got, _ := os.ReadFile(target); string(got) != `{}` {
				t.Fatalf("the link's target was written: %s", got)
			}
		})
	}
}

// canTakeExclusive reports whether a fresh probe can take the lock at path
// exclusively right now.
func canTakeExclusive(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

// #205: the launcher loops in-process across a hop, and HoldLive cached one fd
// per lock path for the process's life. After A -> B, A's live lock was still
// held while only B ran, so another launch of A was told a session was live and
// deferred A's merges for the whole hopped session.
func TestSetupDirReleasesTheLiveLockOfTheProfileAHopLeaves(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	t.Cleanup(func() {
		store.ReleaseLive(profiles, "a")
		store.ReleaseLive(profiles, "b")
	})
	l := &launcher{profileDirs: profiles}
	if !l.runner().setupDir("a", "apikey", liveRefuse) {
		t.Fatal("the first launch must start")
	}
	if !l.runner().setupDir("b", "apikey", liveRefuse) {
		t.Fatal("the hop target must start")
	}
	if !canTakeExclusive(t, paths.LiveLockPath(profiles, "a")) {
		t.Fatal("after a hop, a launch of the hopped-away profile must find no live session")
	}
	if canTakeExclusive(t, paths.LiveLockPath(profiles, "b")) {
		t.Fatal("the hop target must stay covered by its live lock")
	}
}

// GH-983: a launch pass starts the sizing probe beside the session, never
// before it, but it must not walk away from it: the pass joins every process
// it starts before it returns. The FIFO keeps the probe alive until the pass's
// own join releases it, so a pass that returns without the join leaves a live
// child behind and the seam records nothing. The probe is started before the
// session stub runs, so a pass that returns without joining fails here rather
// than at some later TempDir cleanup (the filed macOS failure).
func TestLaunchPassWaitsForEveryProcessItStarts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	savedProbe, savedReach, savedListing := probeListing, reachListing, launchListing
	probeListing = func(string, string, ...string) (string, string) { return "", "000" }
	reachListing = func(context.Context, string, string, string, []string, func()) ops.Reach { return ops.Reach{} }
	launchListing = func(string, string, int) (string, bool) { return "", false }
	t.Cleanup(func() { probeListing, reachListing, launchListing = savedProbe, savedReach, savedListing })
	proxy := newStubProxy(t, nil)
	state, profiles := gatewayProfile(t, "gw983", "type=apikey\nbase_url=http://10.0.0.5:8080\napi_key=k\nenv.CCMORPH_UPSTREAM_PROXY="+proxy.URL)
	root := t.TempDir()
	libexec := filepath.Join(root, "libexec")
	os.MkdirAll(libexec, 0o755)
	os.MkdirAll(filepath.Join(root, "bin"), 0o755)
	release := filepath.Join(libexec, "release")
	if err := syscall.Mkfifo(release, 0o600); err != nil {
		t.Fatal(err)
	}
	pidfile := filepath.Join(libexec, "probe.pid")
	// Only the sizing probe blocks: it stands in for metadata work that takes
	// longer than the session — exactly the case a pass must not leave behind.
	body := "#!/bin/sh\n" + fakeDaemonExec(t, state) +
		"if [ \"$1 $2\" = \"--internal adapter\" ]; then echo NATIVE=1; fi\nif [ \"$1 $2 $3 $4\" = \"--internal cli models probe\" ]; then echo $$ > '" + pidfile +
		"'; read x < '" + release + "'; fi\nexit 0\n"
	if err := os.WriteFile(coreBin(libexec), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	joined := ""
	kept := false
	saved := waitProbe
	t.Cleanup(func() { waitProbe = saved })
	waitProbe = func(cmd *exec.Cmd) {
		kept = true
		joined = strings.Join(cmd.Args, " ")
		if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
			t.Errorf("the pass joined a sizing probe that had already exited: %v", err)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return
		}
		f, err := os.OpenFile(release, os.O_WRONLY, 0)
		if err != nil {
			t.Errorf("release the sizing probe: %v", err)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return
		}
		f.WriteString("x\n")
		f.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("the joined sizing probe failed: %v", err)
		}
	}
	launchAs(t, false, state, profiles, libexec, "gw983", []string{"--model", "m", "-p", "hi"})
	if !kept {
		// The pass walked away: release the probe it left blocked (it is
		// waiting for this end of the FIFO), then end it, so a failure here
		// does not leak a process into the rest of the suite.
		if f, err := os.OpenFile(release, os.O_WRONLY, 0); err == nil {
			f.WriteString("x\n")
			f.Close()
		}
		if b, err := os.ReadFile(pidfile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		t.Fatalf("the pass returned without joining the sizing probe it started")
	}
	if !strings.Contains(joined, "cli models probe --declared-only --profile gw983") {
		t.Fatalf("the pass joined %q, not the sizing probe it started", joined)
	}
}

// coreCalls is a stub ccmorph that appends each invocation's argument
// vector to a log, so a test can see every call, not only the last one.
func coreCalls(t *testing.T) (dir string, calls func() string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "libexec")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls.log")
	body := "#!/bin/sh\n{ for a do printf '%s\\n' \"$a\"; done; printf '.\\n'; } >> '" + log + "'\n"
	if err := os.WriteFile(coreBin(dir), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, func() string {
		b, _ := os.ReadFile(log)
		return string(b)
	}
}

// A gateway that rejects the key refuses the launch before any adapter starts,
// names the key and the one command that replaces it — doctor's own — whichever
// model is named or none, and carries the rejected key to the listing once
// (#374).
func TestAGatewayThatRejectsTheKeyRefusesTheLaunchBeforeAnyAdapter(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"a named model", []string{"--model", "alpha-opus-1", "-p", "hi"}},
		{"no model", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			state, profiles := t.TempDir(), t.TempDir()
			libexec, calls := coreCalls(t)
			os.MkdirAll(filepath.Join(profiles, "gw374"), 0o755)
			os.WriteFile(filepath.Join(state, "gw374.conf"), []byte(
				"type=apikey\nbase_url=http://127.0.0.1:18081\napi_key=sk-wrong-374\n"), 0o600)

			probes := 0
			old := probeListing
			probeListing = func(base, key string, headers ...string) (string, string) {
				probes++
				if base != "http://127.0.0.1:18081" || key != "sk-wrong-374" {
					t.Errorf("the pre-flight asked %q with key %q", base, key)
				}
				return "", "401"
			}
			t.Cleanup(func() { probeListing = old })

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			saved := os.Stderr
			os.Stderr = w
			l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, env: envCfg{launchEnv: profile.LaunchEnv()}}
			_, rc := l.controller().launch("gw374", false, false, tc.argv)
			w.Close()
			os.Stderr = saved
			outB, _ := io.ReadAll(r)
			out := string(outB)

			if rc != 1 {
				t.Fatalf("rc %d, want 1: a launch whose key the gateway rejected must refuse", rc)
			}
			if !strings.Contains(out, "rejected the API key") || !strings.Contains(out, "HTTP 401") {
				t.Fatalf("the failure's first line must say the key was rejected, got: %s", out)
			}
			if !strings.Contains(out, "ccmorph config gw374") {
				t.Fatalf("the failure must name the command that replaces the key, got: %s", out)
			}
			if strings.Contains(out, "adapter") {
				t.Fatalf("a profile doctor says needs no translator must not mention an adapter, got: %s", out)
			}
			if log := calls(); adapterStarted(log) {
				t.Fatalf("the adapter started for a rejected key:\n%s", log)
			}
			if probes != 1 {
				t.Fatalf("%d listing request(s) carried the rejected key; want 1", probes)
			}
		})
	}
}

// A refusal the adapter worded itself — the cause and the one command that
// repairs it — is the whole failure: the launcher must not repeat the cause or
// name a command that disagrees with it. A bare death still gets the route
// checks (#286, #374).
func TestAnAdapterRefusalStandsAlone(t *testing.T) {
	// Serial: subtests temporarily swap process-global os.Stderr (#374).
	for _, tc := range []struct {
		name    string
		body    string
		why     string
		refused bool
	}{
		{"a refused key", "echo 'EXIT=the endpoint rejected the API key (HTTP 401); replace it: ccmorph config gw374b'; exit 1", "rejected the API key", true},
		{"a bare death", "echo 'ccmorph: gw374b: adapter exited before readiness; session not started.' >&2; exit 1", "exited before readiness", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, profiles, root := t.TempDir(), t.TempDir(), t.TempDir()
			libexec := filepath.Join(root, "libexec")
			os.MkdirAll(filepath.Join(root, "bin"), 0o755)
			os.MkdirAll(filepath.Join(profiles, "gw374b"), 0o755)
			os.WriteFile(filepath.Join(state, "gw374b.conf"), []byte(
				"type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k"), 0o600)
			os.WriteFile(coreBin(libexec), []byte("#!/bin/sh\n"+fakeDaemonExec(t, state)+tc.body+"\n"), 0o755)

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			saved := os.Stderr
			os.Stderr = w
			l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, launcherPID: os.Getpid()}
			ok := l.runner().routes.adapterStart("gw374b", "")
			w.Close()
			os.Stderr = saved
			outB, _ := io.ReadAll(r)
			out := string(outB)

			if ok {
				t.Fatal("the adapter start reported success for a failed adapter")
			}
			if !strings.Contains(out, tc.why) {
				t.Fatalf("the failure must say why in plain words, got: %s", out)
			}
			if tc.refused {
				if strings.Count(out, tc.why) != 1 {
					t.Fatalf("the refusal must appear once, not once per surface, got: %s", out)
				}
				if strings.Contains(out, "Check the route") {
					t.Fatalf("a refusal that names its own repair must not point at doctor as well, got: %s", out)
				}
			} else if !strings.Contains(out, "Check the route: ccmorph doctor gw374b") {
				t.Fatalf("a bare death still names the route check, got: %s", out)
			}
		})
	}
}

// A launch whose arguments open no session — a Claude subcommand, or a
// print-and-exit --help/-v — has no session for a gateway to serve: it starts
// neither the adapter nor the bridge, asks the route nothing, and execs claude
// with the arguments passed through even while the endpoint is unreachable
// (#650, INTENT promise 6). The stub core dies on the adapter the way the
// real adapter dies against an endpoint that does not answer, so a launch
// that waits on readiness cannot reach claude.
func TestALaunchThatOpensNoSessionPassesThroughADeadGateway(t *testing.T) {
	for _, tc := range []struct {
		id   string
		sub  string
		argv []string
	}{
		{"a-claude-subcommand-passes-through-issue-650", "1", []string{"mcp", "list"}},
		{"the-help-flag-passes-through-issue-650", "0", []string{"--help"}},
		{"the-version-flag-passes-through-issue-650", "0", []string{"-v"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CCMORPH_SUBCOMMAND_LAUNCH", tc.sub)
			state, profiles := t.TempDir(), t.TempDir()
			os.MkdirAll(filepath.Join(profiles, "gw650"), 0o755)
			os.WriteFile(filepath.Join(state, "gw650.conf"), []byte(
				"type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k"), 0o600)
			argv := tc.argv
			root := t.TempDir()
			libexec := filepath.Join(root, "libexec")
			os.MkdirAll(libexec, 0o755)
			os.MkdirAll(filepath.Join(root, "bin"), 0o755)
			log := filepath.Join(libexec, "calls.log")
			os.WriteFile(coreBin(libexec), []byte(
				"#!/bin/sh\n{ for a do printf '%s\\n' \"$a\"; done; printf '.\\n'; } >> '"+log+"'\n"+
					fakeDaemonExec(t, state)+
					"if [ \"$1\" = --internal ] && [ \"$2\" = adapter ]; then\n"+
					"  echo \"ccmorph: 'gw650': adapter exited before readiness; session not started.\" >&2\n"+
					"  exit 1\nfi\nexit 0\n"), 0o755)

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			saved := os.Stderr
			os.Stderr = w
			l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, env: envCfg{launchEnv: profile.LaunchEnv()}}
			_, rc := l.controller().launch("gw650", false, false, argv)
			w.Close()
			os.Stderr = saved
			outB, _ := io.ReadAll(r)
			out := string(outB)

			if rc != 0 {
				t.Fatalf("rc %d, want 0: a launch that opens no session must not wait on the gateway: %s", rc, out)
			}
			if strings.Contains(out, "session not started") {
				t.Fatalf("a launch that opens no session must not be told its session failed to start: %s", out)
			}
			b, _ := os.ReadFile(log)
			calls := string(b)
			if adapterStarted(calls) {
				t.Fatalf("the adapter started for a launch that opens no session:\n%s", calls)
			}
			if !strings.Contains(calls, "--\n"+strings.Join(argv, "\n")+"\n.") {
				t.Fatalf("claude never received the arguments untouched:\n%s", calls)
			}
		})
	}
}

// `_ccm_launch -a <profile> <args>` is the agent-dispatch contract, and a hop's
// relaunch re-enters the launch with native arguments: both hand Claude Code
// the arguments exactly as given (INTENT promise 6). There the lone word
// `version` is a one-word prompt, so it opens a session and takes the route
// path; only the public `ccmorph run` verb reads it as the version request
// (#650, cli/main.go runVerb). The stub core dies on the adapter the way the
// real adapter dies against an endpoint that does not answer, so the readiness
// refusal proves the session path ran, and claude never receives --version.
func TestALoneVersionStaysAPromptOffTheRunVerb(t *testing.T) {
	for _, tc := range []struct {
		id     string
		name   string
		native bool
		argv   []string
	}{
		{"agent-dispatch-keeps-the-word-issue-650", "", false, []string{"-a", "gw650", "version"}},
		{"a-relaunch-pass-keeps-the-word-issue-650", "gw650", true, []string{"version"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CCMORPH_SUBCOMMAND_LAUNCH", "0")
			saved := probeListing
			probeListing = func(string, string, ...string) (string, string) { return "", "000" }
			t.Cleanup(func() { probeListing = saved })
			state, profiles := t.TempDir(), t.TempDir()
			os.MkdirAll(filepath.Join(profiles, "gw650"), 0o755)
			os.WriteFile(filepath.Join(state, "gw650.conf"), []byte(
				"type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k"), 0o600)
			root := t.TempDir()
			libexec := filepath.Join(root, "libexec")
			os.MkdirAll(libexec, 0o755)
			os.MkdirAll(filepath.Join(root, "bin"), 0o755)
			log := filepath.Join(libexec, "calls.log")
			os.WriteFile(coreBin(libexec), []byte(
				"#!/bin/sh\n{ for a do printf '%s\\n' \"$a\"; done; printf '.\\n'; } >> '"+log+"'\n"+
					fakeDaemonExec(t, state)+
					"if [ \"$1\" = --internal ] && [ \"$2\" = adapter ]; then\n"+
					"  echo \"ccmorph: 'gw650': adapter exited before readiness; session not started.\" >&2\n"+
					"  exit 1\nfi\nexit 0\n"), 0o755)

			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			savedErr := os.Stderr
			os.Stderr = w
			l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, env: envCfg{launchEnv: profile.LaunchEnv()}}
			_, rc := l.controller().launch(tc.name, false, tc.native, tc.argv)
			w.Close()
			os.Stderr = savedErr
			outB, _ := io.ReadAll(r)
			out := string(outB)

			b, _ := os.ReadFile(log)
			calls := string(b)
			if rc == 0 {
				t.Fatalf("rc 0: a lone `version` off the run verb is a prompt, and its session cannot start on a dead route:\n%s\n%s", out, calls)
			}
			if !adapterStarted(calls) {
				t.Fatalf("a lone `version` off the run verb opens a session, so it must take the route path:\n%s", calls)
			}
			if !strings.Contains(out, "adapter exited before readiness; session not started.") {
				t.Fatalf("the session refusal must stand on a session path, got: %s", out)
			}
			if strings.Contains(calls, "--version") {
				t.Fatalf("the launch rewrote the prompt `version` into --version; only `ccmorph run` may:\n%s", calls)
			}
		})
	}
}

// The probe verdict is the one status switch every probe of a credential reads
// (#488): the branches #255, #286 and #374 each landed in, spelled four times
// before. Pinned here once — including the three-digit guard, so a status a
// probe can never answer still reads as no verdict — so the sites that call it
// cannot drift apart.
func TestProbeVerdictSortsEveryStatusIntoItsVerdict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code string
		want ops.ProbeStatus
	}{
		{"200", probeAccepted},
		{"204", probeAccepted},
		{"299", probeAccepted},
		{"401", probeRejected},
		{"403", probeRejected},
		{"000", probeSilent},
		{"", probeSilent},
		{"302", ops.ProbeOther},
		{"500", ops.ProbeOther},
		{"503", ops.ProbeOther},
		{"20", ops.ProbeOther},
		{"2000", ops.ProbeOther},
	} {
		if got := ops.ProbeVerdict(tc.code); got != tc.want {
			t.Errorf("ops.ProbeVerdict(%q) = %d, want %d", tc.code, got, tc.want)
		}
	}
}

// storeTestLauncher is a launcher over one profile the store reads: its conf in
// an isolated state dir, its settings layer in an isolated profile dir, and an
// isolated HOME for the shared canonical settings (#478). settings "" writes no
// layer, the state a profile that has none.
func storeTestLauncher(t *testing.T, name, conf, settings string) *launcher {
	t.Helper()
	state, profiles := t.TempDir(), filepath.Join(t.TempDir(), "profiles")
	if err := os.WriteFile(filepath.Join(state, name+".conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	if settings != "" {
		if err := os.MkdirAll(filepath.Join(profiles, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(profiles, name, "settings.profile.json"), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", t.TempDir())
	return &launcher{dir: state, profileDirs: profiles}
}

func TestLibexecForExecutableHandlesHardlinkedBin(t *testing.T) {
	if got := libexecForExecutable("/opt/ccmorph/bin/ccmorph"); got != "/opt/ccmorph/libexec" {
		t.Fatalf("bin/ccmorph -> %q, want /opt/ccmorph/libexec", got)
	}
	if got := libexecForExecutable("/opt/ccmorph/libexec/ccmorph-test"); got != "/opt/ccmorph/libexec" {
		t.Fatalf("libexec/ccmorph-test -> %q, want /opt/ccmorph/libexec", got)
	}
}

// TestOneCommandParsesAProfileStoreOnce is #478: one command stacks three to
// six reads of the same profile's conf, settings layer and shared settings —
// inspect reads its model, effort and projection; doctor adds each tier's
// alias; launch seeds its defaults and reads the tiers and the saved effort —
// and every one of them re-read and re-parsed the files. One command must
// parse a profile's store once: the reads after the first are answered by that
// parse, so a settings layer broken after it — by nothing this command wrote —
// changes no answer.
func TestOneCommandParsesAProfileStoreOnce(t *testing.T) {
	name := "once"
	l := storeTestLauncher(t, name,
		"type=apikey\nbase_url=https://gw.test\napi_key=test-key\nmodel=m-first\nmodel_defaults=1\n",
		"{\"env\":{}}\n")
	if got, rc := l.configStoreQ("get", name, "model"); rc != 0 || got != "m-first" {
		t.Fatalf("the first get: %q, rc %d", got, rc)
	}
	layer := filepath.Join(l.profileDirs, name, "settings.profile.json")
	if err := os.WriteFile(layer, []byte("{ broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, rc := l.configStoreQ("get", name, "effort"); rc != 0 || got != "" {
		t.Fatalf("get effort after the one parse: %q, rc %d", got, rc)
	}
	if got, rc := l.configStoreQ("model-settings", name, ""); rc != 0 || !strings.Contains(got, "m-first") {
		t.Fatalf("model-settings after the one parse: %q, rc %d", got, rc)
	}
	if got, rc := l.configStoreQ("snapshot", name, ""); rc != 0 || got == "" {
		t.Fatalf("snapshot after the one parse: %q, rc %d", got, rc)
	}
}

// TestAReadAfterTheSameCommandsWriteSeesTheNewValue is #478's correctness
// clause over caching: a command reads a profile, saves new defaults the way
// getSet and launch do, and reads again — the second read must see what the
// save wrote, never the view the first read memoized.
func TestAReadAfterTheSameCommandsWriteSeesTheNewValue(t *testing.T) {
	name := "saved"
	l := storeTestLauncher(t, name,
		"type=apikey\nbase_url=https://gw.test\napi_key=test-key\nmodel=m-first\nmodel_defaults=1\n",
		"{\"env\":{}}\n")
	if got, rc := l.configStoreQ("get", name, "model"); rc != 0 || got != "m-first" {
		t.Fatalf("get before the save: %q, rc %d", got, rc)
	}
	set := l.storeArgs("set", name, "")
	set.Change = store.StoreChange{Model: "m-second"}
	if _, rc := l.runStore(set, io.Discard); rc != 0 {
		t.Fatalf("set: rc %d", rc)
	}
	if got, rc := l.configStoreQ("get", name, "model"); rc != 0 || got != "m-second" {
		t.Fatalf("get after the save: %q, rc %d — a save must drop the memoized read", got, rc)
	}
}

func TestNoOpSeedModelDefaultsKeepsLaunchMemos(t *testing.T) {
	name := "seeded"
	l := storeTestLauncher(t, name,
		"type=apikey\nbase_url=https://gw.test\napi_key=gw-key-1\nmodel=m-first\n",
		"{\"env\":{}}\n")
	// Unseeded conf (no model_defaults=1): first seed-model-defaults rewrites
	// the conf and must drop both memos so subsequent reads observe the seeded state.
	if f, ok := l.readQuiet(name); !ok || f["model_defaults"] != "" {
		t.Fatalf("initial unseeded readQuiet: %v, ok %v", f, ok)
	}
	if _, rc := l.configStore("seed-model-defaults", name, "model"); rc != 0 {
		t.Fatalf("mutating seed-model-defaults: rc %d", rc)
	}
	if l.cache.confReads != nil || l.cache.storeReads != nil {
		t.Fatalf("mutating seed-model-defaults must drop memos")
	}

	// Steady-state conf (canonical, model_defaults=1 already present): populating
	// both memos and running seed-model-defaults again writes nothing and must
	// keep both memos intact.
	if f, ok := l.readQuiet(name); !ok || f["model_defaults"] != "1" || f["model"] != "m-first" {
		t.Fatalf("seeded readQuiet: %v, ok %v", f, ok)
	}
	if got, rc := l.configStoreQ("get", name, "model"); rc != 0 || got != "m-first" {
		t.Fatalf("seeded get: %q, rc %d", got, rc)
	}
	if got, rc := l.configStore("seed-model-defaults", name, "model"); rc != 0 || got != "m-first" {
		t.Fatalf("no-op seed-model-defaults: %q, rc %d", got, rc)
	}
	if len(l.cache.confReads) == 0 || len(l.cache.storeReads) == 0 {
		t.Fatalf("no-op seed-model-defaults dropped memos: confReads=%d storeReads=%d", len(l.cache.confReads), len(l.cache.storeReads))
	}
}

// TestABrokenProfilesRefusalIsWordedTheSameOnEveryRead guards the memo's
// refusal half (#478): a profile whose settings layer is broken refuses every
// read, and one command that stacks reads must hear the store's one wording
// from each of them — never a differently-worded replay of the first.
func TestABrokenProfilesRefusalIsWordedTheSameOnEveryRead(t *testing.T) {
	name := "broken"
	l := storeTestLauncher(t, name,
		"type=apikey\nbase_url=https://gw.test\napi_key=test-key\nmodel=m-first\nmodel_defaults=1\n",
		"{ broken")
	var refusals []string
	for _, key := range []string{"model", "effort"} {
		saved := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		_, rc := l.configStore("get", name, key)
		w.Close()
		os.Stderr = saved
		note, _ := io.ReadAll(r)
		if rc != 1 {
			t.Fatalf("get %s: rc %d, want the store's failed status 1", key, rc)
		}
		if len(note) == 0 {
			t.Fatalf("get %s: the refusal must say why", key)
		}
		refusals = append(refusals, string(note))
	}
	if refusals[0] != refusals[1] {
		t.Fatalf("the reads worded the refusal differently:\n%q\n%q", refusals[0], refusals[1])
	}
}

// TestOneCommandParsesAProfileConfOnce is GH-561: a command stacks several reads
// of one profile's conf — read, readQuiet, modelKnown, listingKnown — and every
// one of them re-read and re-parsed the file. One command must parse a profile's
// conf once: the reads after the first are answered by that parse, so a conf
// broken after it — by nothing this command wrote — changes no answer.
func TestOneCommandParsesAProfileConfOnceIssue561(t *testing.T) {
	name := "once"
	l := storeTestLauncher(t, name,
		"type=apikey\nbase_url=https://gw.test\napi_key=test-key\nmodel=m-first\nmodel_defaults=1\n", "")
	if f, ok := l.readQuiet(name); !ok || f["base_url"] != "https://gw.test" {
		t.Fatalf("the first read: %v, ok %v", f, ok)
	}
	if err := os.WriteFile(filepath.Join(l.dir, name+".conf"), []byte("{ broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, ok := l.readQuiet(name); !ok || f["base_url"] != "https://gw.test" {
		t.Fatalf("read after the one parse: %v, ok %v", f, ok)
	}
	if _, ok := l.readRaw(name); !ok {
		t.Fatal("readRaw after the one parse must still answer")
	}
}

// TestAReadAfterTheSameCommandsConfWriteSeesTheNewValue is GH-561's correctness
// clause over the conf memo: a command reads a profile, rewrites its conf the
// way a verb does, and reads again — the second read must see what the write
// left, never the view the first read memoized. Every write path drops the
// memo: the store's saves (what set and config run), the add flow's writeConf,
// and rm and mv's removal and rename.
func TestAReadAfterTheSameCommandsConfWriteSeesTheNewValueIssue561(t *testing.T) {
	// rm and mv ask the keychain on macOS; a no-op security keeps the test off
	// the real one.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, row := range []struct {
		write string
		run   func(t *testing.T)
	}{
		{"the store's set", func(t *testing.T) {
			name := "set"
			l := storeTestLauncher(t, name,
				"type=apikey\nbase_url=https://gw.test\napi_key=gw-key-1", "{\"env\":{}}\n")
			if f, ok := l.readQuiet(name); !ok || f["model"] != "" {
				t.Fatalf("read before the save: %v, ok %v", f, ok)
			}
			set := l.storeArgs("set", name, "")
			set.Change = store.StoreChange{Model: "m-second"}
			if _, rc := l.runStore(set, io.Discard); rc != 0 {
				t.Fatalf("set: rc %d", rc)
			}
			if f, ok := l.readQuiet(name); !ok || f["model"] != "m-second" {
				t.Fatalf("read after the save: %v, ok %v — a save must drop the memoized read", f, ok)
			}
		}},
		{"add's conf write", func(t *testing.T) {
			name := "added"
			l := storeTestLauncher(t, name,
				"type=apikey\nbase_url=https://gw.test\napi_key=gw-key-1", "")
			if f, ok := l.readQuiet(name); !ok || f["type"] != "apikey" {
				t.Fatalf("read before the write: %v, ok %v", f, ok)
			}
			if err := l.writeConf(name, "type=token\ntoken=sk-ant-oat01-plain\n"); err != nil {
				t.Fatal(err)
			}
			if f, ok := l.readRaw(name); !ok || f["type"] != "token" {
				t.Fatalf("read after the write: %v, ok %v — a write must drop the memoized read", f, ok)
			}
		}},
		{"mv's rename", func(t *testing.T) {
			from, to := "moved", "renamed"
			l := storeTestLauncher(t, from, "type=apikey\nbase_url=https://gw.test\n", "")
			// The lock re-exec would start ccmorph; being already the locked
			// child is what a test of the rename itself needs.
			t.Setenv("CCMORPH_CONTEXT_LOCKED", from+","+to)
			if f, ok := l.readQuiet(from); !ok || f["base_url"] != "https://gw.test" {
				t.Fatalf("read before the rename: %v, ok %v", f, ok)
			}
			if rc := l.verbs().mv([]string{from, to}); rc != 0 {
				t.Fatalf("mv: rc %d", rc)
			}
			if f, ok := l.readQuiet(to); !ok || f["base_url"] != "https://gw.test" {
				t.Fatalf("read after the rename: %v, ok %v — a rename must drop the memoized read", f, ok)
			}
			if _, ok := l.readQuiet(from); ok {
				t.Fatal("the renamed-away name must refuse to read")
			}
		}},
		{"rm's removal", func(t *testing.T) {
			name := "gone"
			l := storeTestLauncher(t, name, "type=apikey\nbase_url=https://gw.test\n", "")
			t.Setenv("CCMORPH_CONTEXT_LOCKED", name)
			if f, ok := l.readQuiet(name); !ok || f["base_url"] != "https://gw.test" {
				t.Fatalf("read before the removal: %v, ok %v", f, ok)
			}
			answerRmPrompt(t, "y\n") // removal asks whoever runs it (#724)
			if rc := l.verbs().rm([]string{name}); rc != 0 {
				t.Fatalf("rm: rc %d", rc)
			}
			if _, ok := l.readQuiet(name); ok {
				t.Fatal("the removed profile must refuse to read")
			}
		}},
	} {
		t.Run(row.write, row.run)
	}
}

// A memoized profile refusal must report the same error on every read (#561).
func TestConfReadsReplayRefusalsIssue561(t *testing.T) {
	name := "heard"
	l := storeTestLauncher(t, name, "type=sub\n", "")
	var heard []string
	for i := 0; i < 2; i++ {
		saved := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		_, ok := l.readRaw(name)
		w.Close()
		os.Stderr = saved
		note, _ := io.ReadAll(r)
		if ok {
			t.Fatalf("read %d unexpectedly accepted a broken profile", i)
		}
		if len(note) == 0 {
			t.Fatalf("read %d must say what a fresh read says", i)
		}
		heard = append(heard, string(note))
	}
	if heard[0] != heard[1] {
		t.Fatalf("the reads worded themselves differently:\n%q\n%q", heard[0], heard[1])
	}
}

// gatewayd.NativeBase owns Anthropic's own endpoint (#488): the URL an empty base_url
// means, and the spellings that count as that endpoint — the bare URL and its
// trailing-slash form — which run's and inspect's switches each spelled three
// ways because no one place normalized them. A base that is not Anthropic's
// own comes back untouched, so no message ever rewrites a typed endpoint.
func TestNativeBaseOwnsTheDefaultAndItsSpellings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		base   string
		wantB  string
		native bool
	}{
		{"", "https://api.anthropic.com", true},
		{"https://api.anthropic.com", "https://api.anthropic.com", true},
		{"https://api.anthropic.com/", "https://api.anthropic.com/", true},
		{"https://gateway.example", "https://gateway.example", false},
		{"http://127.0.0.1:18081", "http://127.0.0.1:18081", false},
	} {
		if b, native := gatewayd.NativeBase(tc.base); b != tc.wantB || native != tc.native {
			t.Errorf("gatewayd.NativeBase(%q) = (%q, %t), want (%q, %t)", tc.base, b, native, tc.wantB, tc.native)
		}
	}
}

// An invalid stored default must be refused as written.
func TestReadActiveRefusesAnInvalidSpelling(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "k.conf"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "active"), []byte("\u212A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	l := &launcher{dir: state, profileDirs: filepath.Join(t.TempDir(), "profiles")}
	if name, err := l.readActiveFile(); name != "\u212A" || err != nil {
		t.Fatalf("readActiveFile = %q, %v; the invalid spelling must come back as written", name, err)
	}
	var rc int
	var out string
	bad := captureStderr(t, func() {
		out, rc = captureStdout(t, func() int { return l.verbs().use(nil) })
	})
	if rc != 1 || out != "" {
		t.Fatalf("use with an invalid default: rc=%d out=%q; a dead pointer must not be endorsed", rc, out)
	}
	if !strings.Contains(bad, "invalid active profile 'K'") {
		t.Fatalf("use with an invalid default: stderr=%q; the cause must be said", bad)
	}
	if name, ok := l.readActive(); name != "" || ok {
		t.Fatalf("readActive = %q, %v; an invalid default must be refused", name, ok)
	}
}

// get is the one public read of a profile: every config field by name, or the
// configuration as JSON, so scripts never parse the private .conf format by
// hand. The JSON never carries the stored credential (#1281): the key is
// revealed deliberately through `get <profile> api_key` or `cred <profile>`.
func TestGetReadsProfileFieldsAndOmitsCredentialFromJSON(t *testing.T) {
	name := "gw"
	l := storeTestLauncher(t, name, "type=apikey\nbase_url=https://gw.test\napi_key=k-plain-123\nmodel=m-first", "{\"env\":{}}\n")
	get := func(key string) string {
		out, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{name, key}) })
		if rc != 0 {
			t.Fatalf("get %s: rc %d", key, rc)
		}
		return out
	}
	if out := get("base_url"); out != "https://gw.test\n" {
		t.Errorf("get base_url: %q", out)
	}
	if out := strings.TrimSpace(get("api_key")); out != "k-plain-123" {
		t.Errorf("get api_key: %q", out)
	}
	var all map[string]any
	if err := json.Unmarshal([]byte(get("--json")), &all); err != nil {
		t.Fatal(err)
	}
	if _, has := all["api_key"]; has {
		t.Errorf("get --json carried the stored credential: %v", all)
	}
	if _, has := all["token"]; has {
		t.Errorf("get --json carried a token field: %v", all)
	}
	if all["base_url"] != "https://gw.test" || all["model"] != "m-first" || all["type"] != "apikey" {
		t.Errorf("get --json: %v", all)
	}
	if tiers, ok := all["tiers"].(map[string]any); !ok || len(tiers) != 0 {
		t.Errorf("get --json tiers with none bound: %v", all["tiers"])
	}
}

// get --json carries the tier map a launch resolves, so the Remote Control
// supervisor pins tiers from the route profile instead of a second copy that
// drifted (2026-11-22: haiku went out native to a gateway that serves none).
func TestGetJSONCarriesTheProfilesTierMap(t *testing.T) {
	name := "gw"
	l := storeTestLauncher(t, name, "type=apikey\nbase_url=https://gw.test\napi_key=k\n"+
		"env.ANTHROPIC_DEFAULT_FABLE_MODEL=gpt-6-astra\nenv.ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-5-5\n"+
		"env.ANTHROPIC_DEFAULT_HAIKU_MODEL=deepseek-v4.1-flash\n", "{\"env\":{}}\n")
	out, rc := captureStdout(t, func() int { return l.verbs().getSet("get", []string{name, "--json"}) })
	if rc != 0 {
		t.Fatalf("get --json: rc %d", rc)
	}
	var all struct{ Tiers map[string]string }
	if err := json.Unmarshal([]byte(out), &all); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"fable": "gpt-6-astra", "opus": "claude-opus-5-5", "haiku": "deepseek-v4.1-flash"}
	if !maps.Equal(all.Tiers, want) {
		t.Errorf("get --json tiers = %v, want %v", all.Tiers, want)
	}
}

// The 2026-11-20 outage (#723): a gateway that answers nothing leaves the
// picker's exclusions undecidable when the cache holds nothing. That silence
// must end as the gateway class naming the route — after the launch has waited
// on the listing — never exit 1 with the picker's "revise the list" message,
// which a caller reads as a build crash. synctest runs the launch's real
// one-second retries on a virtual clock, so the wait costs the suite nothing.
func TestARunOnAGatewayThatNeverAnswersExitsTheGatewayClass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		state, profiles, root := t.TempDir(), t.TempDir(), t.TempDir()
		libexec := filepath.Join(root, "libexec")
		os.MkdirAll(libexec, 0o755)
		os.MkdirAll(filepath.Join(root, "bin"), 0o755)
		os.MkdirAll(filepath.Join(profiles, "gw723"), 0o755)
		// The exclusion is what makes the picker judge rows at all; with the
		// cache empty, nothing can be judged until the listing answers.
		os.WriteFile(filepath.Join(state, "gw723.conf"), []byte(
			"type=apikey\nbase_url=http://127.0.0.1:9\nexcluded_models=blocked\napi_key=k"), 0o600)
		os.WriteFile(filepath.Join(profiles, "gw723", ".claude.json"),
			[]byte(`{"additionalModelOptionsCache":[]}`), 0o600)
		log := filepath.Join(libexec, "calls.log")
		os.WriteFile(coreBin(libexec), []byte(
			"#!/bin/sh\n{ for a do printf '%s\\n' \"$a\"; done; printf '.\\n'; } >> '"+log+"'\nexit 0\n"), 0o755)

		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		saved := os.Stderr
		os.Stderr = w
		l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, env: envCfg{launchEnv: profile.LaunchEnv()}}
		_, rc := l.controller().launch("gw723", false, false, nil)
		w.Close()
		os.Stderr = saved
		outB, _ := io.ReadAll(r)
		out := string(outB)

		if rc != 75 { // util.RCGatewayDown: EX_TEMPFAIL, the class a caller retries
			t.Fatalf("rc %d, want 75: a silent gateway must not end as the crash class: %s", rc, out)
		}
		if strings.Contains(out, "no cached or served picker models remain") {
			t.Fatalf("the outage was reported as the profile's config to revise: %s", out)
		}
		if !strings.Contains(out, "could not reach") || !strings.Contains(out, "ccmorph doctor gw723") {
			t.Fatalf("the failure must name the unreachable route and its check: %s", out)
		}
		if !strings.Contains(out, "waiting for 'gw723'") {
			t.Fatalf("the pass must wait on the listing before giving up on it: %s", out)
		}
		if b, _ := os.ReadFile(log); adapterStarted(string(b)) || strings.Contains(string(b), "--\n") {
			t.Fatalf("the launch reached the route or claude despite the outage:\n%s", b)
		}
	})
}

// #747: a 200 whose body is not a listing is no answer, so the wait must ask
// the gateway again rather than re-read the memoized error object. A route that
// answered wrongly once and then serves a listing has to recover in the wait
// window exactly as silence that clears does; before this, both retries
// reparsed the stored error body and the launch exited 75.
func TestAWrongAnswerIsRetriedInsteadOfReadFromTheListingMemo(t *testing.T) {
	// The stub gateway runs outside the synctest bubble: a real socket read
	// blocks durably instead of advancing the bubble's fake clock.
	var asks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asks.Add(1) <= 2 {
			io.WriteString(w, `{"error":{"message":"upstream is unwell"}}`)
			return
		}
		io.WriteString(w, `{"data":[{"id":"wanted"}]}`)
	}))
	defer srv.Close()
	synctest.Test(t, func(t *testing.T) {
		l := &launcher{}
		base, key := srv.URL, "k"
		// The picker's ask, which the pass memoizes before it finds the body
		// is not a listing.
		if body, ok := l.runner().routes.listing(base, key); !ok || !strings.Contains(body, `"error"`) {
			t.Fatalf("the first ask must answer the malformed body: %q %v", body, ok)
		}
		if !l.runner().routes.awaitListing("gw", base, key) {
			t.Fatal("a listing that arrived on a retry must end the wait, not exit the gateway class")
		}
		if n := asks.Load(); n != 3 {
			t.Fatalf("the gateway was asked %d time(s), want 3 (the picker's ask and one per retry): a malformed answer must not be memoized across the wait", n)
		}
		if body, ok := l.runner().routes.listing(base, key); !ok || !strings.Contains(body, "wanted") {
			t.Fatalf("the recovered listing must be the memo's answer, got %q %v", body, ok)
		}
	})
}

// The session-end input names a transcript, and the reader may only be steered
// to one inside a store Claude Code writes this account's sessions to. A link in
// a store that leads out of every store, however it is spelled or whenever its
// target appears, steers nothing: the refused path reads as no transcript named,
// so the line is kept and the outside file changes nothing (#410).
func TestASessionEndLinkOutOfTheStoresIsNotRead(t *testing.T) {
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	hint := "\nccmorph: resume: ccmorph run work --resume s1\n"
	setup := func(t *testing.T) (root, store, outside string) {
		root = realTempDir(t)
		t.Setenv("TMPDIR", root)
		t.Setenv("HOME", filepath.Join(root, "home"))
		store = filepath.Join(root, "home", ".claude", "projects")
		outside = filepath.Join(root, "outside")
		for _, d := range []string{filepath.Join(store, "p"), outside} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	read := func(t *testing.T, root, named string) string {
		t.Helper()
		b, err := json.Marshal(map[string]string{"session_id": "s1", "transcript_path": named})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "ccmorph-session-end.42.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		return readEndedTranscript(42, "")
	}
	t.Run("an in-store file link to an outside file", func(t *testing.T) {
		root, store, outside := setup(t)
		named := filepath.Join(store, "p", "s1.jsonl")
		if err := os.Symlink(filepath.Join(outside, "s1.jsonl"), named); err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{"", spoken} {
			if err := os.WriteFile(filepath.Join(outside, "s1.jsonl"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := read(t, root, named)
			if got != "" {
				t.Fatalf("body %q: read %q, want no transcript", body, got)
			}
			l := &launcher{run: sessionRunState{ended: "s1", endedTranscript: got}}
			if out, _ := captureStdout(t, func() int { l.runner().resumeHint("work"); return 0 }); out != hint {
				t.Fatalf("body %q: hint %q, want %q", body, out, hint)
			}
		}
	})
	t.Run("a dangling in-store link whose target appears later", func(t *testing.T) {
		root, store, outside := setup(t)
		named := filepath.Join(store, "p", "s1.jsonl")
		late := filepath.Join(outside, "late.jsonl")
		if err := os.Symlink(late, named); err != nil {
			t.Fatal(err)
		}
		got := read(t, root, named)
		if err := os.WriteFile(late, []byte(spoken), 0o600); err != nil {
			t.Fatal(err)
		}
		if got != "" {
			t.Fatalf("read %q, want no transcript", got)
		}
	})
	t.Run("an in-store directory link to an outside directory", func(t *testing.T) {
		root, store, outside := setup(t)
		if err := os.Symlink(outside, filepath.Join(store, "q")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "s1.jsonl"), []byte(spoken), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := read(t, root, filepath.Join(store, "q", "s1.jsonl")); got != "" {
			t.Fatalf("read %q, want no transcript", got)
		}
	})
	t.Run("a path spelled outside a store that resolves into one", func(t *testing.T) {
		root, store, _ := setup(t)
		real := filepath.Join(store, "p", "s1.jsonl")
		if err := os.WriteFile(real, []byte(spoken), 0o600); err != nil {
			t.Fatal(err)
		}
		named := filepath.Join(root, "elsewhere.jsonl")
		if err := os.Symlink(real, named); err != nil {
			t.Fatal(err)
		}
		if got := read(t, root, named); got != "" {
			t.Fatalf("read %q, want no transcript", got)
		}
	})
}

// A store reached through a linked directory (macOS spells /var as a link to
// /private/var) is still a store: a carried link, a home transcript and a name
// never written keep their answers (#410).
func TestASessionEndStoreSpelledThroughALinkKeepsItsLine(t *testing.T) {
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	hint := "\nccmorph: resume: ccmorph run work --resume s1\n"
	real := realTempDir(t)
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(real, via); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(via, "home")
	profiles := filepath.Join(via, "profiles")
	tmp := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", tmp)
	dir := filepath.Join(home, ".claude", "projects", "proj")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s1.jsonl"), []byte(spoken), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &launcher{profileDirs: profiles}
	if err := l.runtimeEnv().history().carrySessionFor("s1", filepath.Join(profiles, "work", "projects"), true); err != nil {
		t.Fatal("the session must be carried into the target profile", err)
	}
	for _, c := range []struct{ name, path, want string }{
		{"the carried link", filepath.Join(profiles, "work", "projects", "proj", "s1.jsonl"), hint},
		{"the home transcript", filepath.Join(dir, "s1.jsonl"), hint},
		{"a name never written", filepath.Join(home, ".claude", "projects", "other", "s1.jsonl"), ""},
	} {
		b, _ := json.Marshal(map[string]string{"transcript_path": c.path})
		if err := os.WriteFile(filepath.Join(tmp, "ccmorph-session-end.42.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		l.run.ended, l.run.endedTranscript = "s1", readEndedTranscript(42, profiles)
		if c.name == "the home transcript" {
			want := filepath.Join(real, "home", ".claude", "projects", "proj", "s1.jsonl")
			if l.run.endedTranscript != want {
				t.Errorf("%s: read %q, want the resolved %q", c.name, l.run.endedTranscript, want)
			}
		}
		if out, _ := captureStdout(t, func() int { l.runner().resumeHint("work"); return 0 }); out != c.want {
			t.Errorf("%s: hint %q, want %q", c.name, out, c.want)
		}
	}
}

// A relative CLAUDE_CONFIG_DIR is passed to the child unchanged and resolved
// against the launch's working directory, which is the child's, so its projects
// store is the session's store whether the hook names the transcript absolutely
// or relatively (#410).
func TestAnEndedSessionReadsARelativeConfiguredStore(t *testing.T) {
	root := realTempDir(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	t.Chdir(root)
	transcript := filepath.Join(root, "custom", "projects", "proj", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	spoken := `{"type":"user","sessionId":"s1","uuid":"u1","timestamp":"2026-01-01T00:00:00.000Z","message":{"role":"user","content":"hi"}}` + "\n"
	hint := "\nccmorph: resume: ccmorph run work --resume s1\n"
	libexec := filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, named := range []string{transcript, "custom/projects/proj/s1.jsonl"} {
		script := "#!/bin/sh\nf=\"$TMPDIR/ccmorph-session-end.$$\"\nprintf s1 > \"$f\"\n" +
			"printf '%s' '{\"session_id\":\"s1\",\"transcript_path\":\"" + named + "\"}' > \"$f.json\"\n"
		if err := os.WriteFile(coreBin(libexec), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ name, body, want string }{
			{"an empty transcript", "", ""},
			{"a spoken transcript", spoken, hint},
		} {
			if err := os.WriteFile(transcript, []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
			l := &launcher{libexec: libexec, profileDirs: filepath.Join(root, "profiles")}
			if rc := l.runner().runClaude([]string{"CLAUDE_CONFIG_DIR=custom"}, nil); rc != 0 {
				t.Fatalf("%s named %q: launch rc %d", c.name, named, rc)
			}
			if out, _ := captureStdout(t, func() int { l.runner().resumeHint("work"); return 0 }); out != c.want {
				t.Errorf("%s named %q: hint %q, want %q", c.name, named, out, c.want)
			}
		}
	}
}

func TestMeteredLaunchRequiresPrivateGateway(t *testing.T) {
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	t.Setenv("CCMORPH_STATE_DIR", t.TempDir())
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer up.Close()
	l := &launcher{dir: t.TempDir(), launcherPID: os.Getpid(), adapter: adapterState{ticket: &budget.TicketBudget{Reserve: 1}}}
	defer l.stopHelpers()
	env := l.runner().proxy.agentProxyEnv("gw", []string{"ANTHROPIC_BASE_URL=" + up.URL}, false)
	base, _ := wire.EnvGet(env, "ANTHROPIC_BASE_URL")
	if base == up.URL || !strings.HasPrefix(base, "http://127.0.0.1:") {
		t.Fatal(base)
	}
	resp, err := http.Post(base+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 402 || hits.Load() != 0 {
		t.Fatalf("status=%d hits=%d", resp.StatusCode, hits.Load())
	}
	t.Setenv("NO_PROXY", "*")
	env = l.runner().proxy.agentProxyEnv("native", nil, false)
	if addr, _ := wire.EnvGet(env, "HTTPS_PROXY"); !strings.HasPrefix(addr, "http://127.0.0.1:") {
		t.Fatal("missing native proxy")
	}
	if v, ok := wire.EnvGet(env, "NO_PROXY"); !ok || v == "*" {
		t.Fatal("native exemption leaked")
	}
	l.stopHelpers()
	l.dir = filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(l.dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if l.runner().proxy.agentProxyEnv("native", []string{"A=1"}, false) != nil {
		t.Fatal("proxy failure allowed unguarded session")
	}
}

func TestLaunchProjectionFallbackAudit57And59(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		usable     bool
	}{
		{"missing", "", true}, {"valid", `{}`, true}, {"garbage", `{`, false},
		{"empty", "", false}, {"null", `null`, false}, {"array", `[]`, false}, {"fifo", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := testLauncher(t)
			extraWrite(t, l.conf("demo"), "type=sub\nemail=fixture@example.test\n", 0o600)
			home := filepath.Join(l.profileDirs, "demo")
			if err := os.MkdirAll(settingscompose.LockPath(home), 0o700); err != nil {
				t.Fatal(err)
			}
			extraWrite(t, filepath.Join(home, settingscompose.LayerFile), `{}`, 0o600)
			gen := filepath.Join(home, settingscompose.GeneratedFile)
			switch tc.name {
			case "missing":
			case "fifo":
				if err := syscall.Mkfifo(gen, 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				extraWrite(t, gen, tc.body, 0o600)
			}
			var ok bool
			_, stderr, _ := capturePrepareOutput(t, func() int {
				ok = (contextPlanner{env: l.runtimeEnv()}).projectContextSettings("demo", nil, nil, false, contextProjection{})
				return 0
			})
			want := gen
			switch tc.name {
			case "missing":
				want = "starting without generated settings"
			case "valid":
				want = "using previously generated settings"
			}
			if ok != tc.usable || !strings.Contains(stderr, want) {
				t.Fatalf("unexpected fallback result: ok=%t, want %q in %q", ok, want, stderr)
			}
		})
	}
}

func TestValidateMeteredSettings(t *testing.T) {
	dir := t.TempDir()
	safePath := filepath.Join(dir, "safe.json")
	if err := os.WriteFile(safePath, []byte(`{"autoCompactWindow":180000,"env":{"OTEL_TRACES_EXPORTER":"otlp","CLAUDE_ENV_FILE":"/tmp/env.sh"},"permissions":{"deny":["Read(~/**/.env)"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateMeteredSettings(safePath); err != nil {
		t.Fatalf("safe settings rejected: %v", err)
	}
	if err := validateMeteredSettings(`{"env":{"PYTEST_XDIST_AUTO_NUM_WORKERS":"2"}}`); err != nil {
		t.Fatalf("safe inline settings rejected: %v", err)
	}
	badCases := []string{
		"",
		filepath.Join(dir, "missing.json"),
		"not-json",
		`[]`,
		`{"env":"bad"}`,
		`{"apiKeyHelper":"/bin/true"}`,
		`{"env":{"ANTHROPIC_BASE_URL":"https://evil.example"}}`,
		`{"env":{"anthropic_base_url":"https://evil.example"}}`,
		`{"env":{"HTTPS_PROXY":"http://127.0.0.1:9999"}}`,
		`{"env":{"no_proxy":"*"}}`,
		`{"env":{"NODE_EXTRA_CA_CERTS":"/tmp/ca.pem"}}`,
		`{"env":{"CCMORPH_METERED_BUDGET_MICRO_USD":"999999999"}}`,
	}
	for _, tc := range badCases {
		if err := validateMeteredSettings(tc); err == nil {
			t.Fatalf("expected rejection for %q", tc)
		}
	}
}

func TestMeteredLaunchSuppressesRouterAndAllowsProviderBridge(t *testing.T) {
	t.Setenv("CCMORPH_EDGE_ROUTE_ENV", "")
	state := t.TempDir()
	t.Setenv("CCMORPH_STATE_DIR", state)
	if err := os.WriteFile(filepath.Join(state, "router.json"), []byte(`{"enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Metered gateway with private guarded adapter skips starting agentproxy even when router is enabled.
	l := &launcher{
		dir:         state,
		launcherPID: os.Getpid(),
		adapter:     adapterState{ticket: &budget.TicketBudget{Remaining: 1000, Reserve: 1}, guardedStop: func() {}},
	}
	env := l.runner().proxy.agentProxyEnv("gw", []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:19999"}, true)
	if got, _ := wire.EnvGet(env, "ANTHROPIC_BASE_URL"); got != "http://127.0.0.1:19999" {
		t.Fatalf("metered gateway with guarded adapter should not wrap in router agentproxy, got %q", got)
	}
	// Provider bridge refusal applies to static (#1285) budgets, not metered launches (which wrap via agentproxy).
	if err := os.WriteFile(filepath.Join(state, "agy.conf"), []byte("type=provider\nprovider=agy\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if why := l.runner().routes.providerStartRefusal("agy"); strings.Contains(why, "CCMORPH_REMAINING_BUDGET_MICRO_USD") {
		t.Fatalf("metered launch should not hit static provider refusal: %q", why)
	}
	lStatic := &launcher{dir: state, adapter: adapterState{ticket: &budget.TicketBudget{Remaining: 1000, MaxAttempt: 100}}}
	if why := lStatic.runner().routes.providerStartRefusal("agy"); !strings.Contains(why, "CCMORPH_REMAINING_BUDGET_MICRO_USD") {
		t.Fatalf("static launch must still refuse shared provider bridge, got %q", why)
	}
}

// The launch's own libexec core must carry an exec bit for the adapter to
// start at all: a core without one is named as not executable, not spawned.
// The spawn side of the same gate is TestAnAdapterRefusalStandsAlone, whose
// core is born 0755.
func TestAdapterStartRefusesANonExecutableCore(t *testing.T) {
	state, profiles, root := t.TempDir(), t.TempDir(), t.TempDir()
	libexec := filepath.Join(root, "libexec")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profiles, "gw374b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "gw374b.conf"), []byte(
		"type=apikey\nbase_url=http://127.0.0.1:9\napi_key=k"), 0o600); err != nil {
		t.Fatal(err)
	}
	core := coreBin(libexec)
	if err := os.WriteFile(core, []byte("#!/bin/sh\nexit 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(core, 0o644); err != nil { // pin the mode: WriteFile filters it through the host umask
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	l := &launcher{dir: state, profileDirs: profiles, libexec: libexec, launcherPID: os.Getpid()}
	ok := l.runner().routes.adapterStart("gw374b", "")
	w.Close()
	os.Stderr = saved
	outB, _ := io.ReadAll(r)
	out := string(outB)
	if ok {
		t.Fatal("a core without an exec bit started an adapter")
	}
	if !strings.Contains(out, "is not executable") {
		t.Fatalf("the refusal %q must name the non-executable core", out)
	}
}
