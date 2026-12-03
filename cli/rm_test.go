package cli

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// answerRmPrompt holds os.Stdin at a pipe carrying `answer` for a whole rm:
// removal asks whoever runs it, not only a terminal (#724), so an in-process
// rm must come with its answer. One line is all the [y/N] prompt reads; a
// second call overwrites the pipe with its own answer.
func answerRmPrompt(t *testing.T, answer string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(answer); err != nil {
		t.Fatal(err)
	}
	w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; r.Close() })
}

// rmStderr runs rm for one name and returns what it printed on stderr with its
// exit status, so a refusal's line is read the way a person reads it.
func rmStderr(t *testing.T, l *launcher, name string) (string, int) {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	rc := l.rm([]string{name})
	w.Close()
	os.Stderr = old
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), rc
}

// stubKeychain points PATH's `security` at a no-op, so rm's keychain deletes on
// macOS never reach the real one.
func stubKeychain(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// GH-449, GH-551: names over MaxNameLen became invalid in #373, and rm used the
// same gate, so a profile made before the limit could only be deleted by hand.
// rm accepts every name whose own files still fit NAME_MAX: the conf and the
// lock are name+5, so 250 is the last storable name — 241, the bridge file's
// name+14, bounds only a file a bridge makes, and a name past it simply has no
// bridge file to remove. A name past the storable bound is still refused,
// naming rm's own bound rather than ValidName's.
func TestRmRemovesAProfileMadeBeforeTheNameLimit(t *testing.T) {
	state, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	stubKeychain(t)
	l := &launcher{dir: state, profileDirs: filepath.Join(home, ".claude")}
	// 245 is the issue's repro, 242 the first name the bridge-file bound
	// refused; 201 is the first legacy name, 250 the last storable one, and
	// 240/241 are the lengths the old test already removed.
	for _, length := range []int{245, profile.MaxNameLen + 1, 240, 241, 242, profile.LegacyMaxNameLen} {
		name := strings.Repeat("n", length)
		conf := filepath.Join(state, name+".conf")
		if err := os.WriteFile(conf, []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// The lock re-exec would start ccmorph-core; being already the locked
		// child is what a test of the removal itself needs.
		t.Setenv("CCMORPH_CONTEXT_LOCKED", name)
		answerRmPrompt(t, "y\n")
		if rc := l.rm([]string{name}); rc != 0 {
			t.Fatalf("rm refused a %d-byte legacy name: rc %d", length, rc)
		}
		if _, err := os.Stat(conf); !os.IsNotExist(err) {
			t.Fatalf("rm left the %d-byte profile's conf behind: %v", length, err)
		}
	}
	// One past the storable bound no such profile can exist: its conf would not
	// fit NAME_MAX either. The refusal names the bound rm applies (#551).
	name := strings.Repeat("n", profile.LegacyMaxNameLen+1)
	t.Setenv("CCMORPH_CONTEXT_LOCKED", name)
	// The answer is held for the name gate too: with no stdin the prompt's
	// own EOF refusal could stand in for the validation refusal, and a
	// validator widened by one would pass for the wrong reason (#724 gate).
	// With the Yes held, only the name gate itself can refuse this rm.
	answerRmPrompt(t, "y\n")
	msg, rc := rmStderr(t, l, name)
	if rc == 0 {
		t.Fatal("rm must still refuse a name whose conf would exceed NAME_MAX")
	}
	if !strings.Contains(msg, "too long; at most 250 of A-Z, a-z, 0-9 and _") {
		t.Fatalf("the refusal must name the bound rm applies, got: %s", msg)
	}
}

// GH-551: rm compared l.active(), whose reader refuses the legacy length, so
// removing the default profile left the active file naming a profile that no
// longer exists — every later default launch answered "invalid active profile"
// until the file was deleted by hand. The clear reads the active file's own
// content, whatever the name's length.
func TestRmClearsTheDefaultItRemovedWhateverTheNameLength(t *testing.T) {
	// 4 is a valid name, so the clear must keep working; 201 is the first
	// legacy name; 245 is one the bridge-file bound used to refuse outright.
	for _, length := range []int{4, profile.MaxNameLen + 1, 245} {
		state, home := t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		stubKeychain(t)
		name := strings.Repeat("w", length)
		l := &launcher{dir: state, profileDirs: filepath.Join(home, ".claude")}
		conf := filepath.Join(state, name+".conf")
		if err := os.WriteFile(conf, []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		active := filepath.Join(state, "active")
		if err := os.WriteFile(active, []byte(name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// The lock re-exec would start ccmorph-core; being already the locked
		// child is what a test of the removal itself needs.
		t.Setenv("CCMORPH_CONTEXT_LOCKED", name)
		answerRmPrompt(t, "y\n")
		msg, rc := rmStderr(t, l, name)
		if rc != 0 {
			t.Fatalf("rm refused a %d-byte default: rc %d: %s", length, rc, msg)
		}
		if _, err := os.Stat(conf); !os.IsNotExist(err) {
			t.Fatalf("rm left the %d-byte profile's conf behind: %v", length, err)
		}
		if _, err := os.Stat(active); !os.IsNotExist(err) {
			t.Fatalf("rm left the active file naming the %d-byte default it removed: %v", length, err)
		}
		// The next default launch must read no default at all, not a refusal.
		if next, ok := l.readActive(); !ok || next != "" {
			t.Fatalf("after removing the %d-byte default, readActive = %q (ok %v)", length, next, ok)
		}
		if strings.Contains(msg, "invalid active profile") {
			t.Fatalf("removing the default must not refuse the name it just removed: %s", msg)
		}
	}
}

// GH-915: `.conf` and `..conf` are listed by the scanner under the stems ""
// and ".", and a removal that admitted either resolved <profiles>/"" and
// <profiles>/. to the profiles directory itself — one attempt deleted every
// profile's private state. A missing or empty operand is a usage fault before
// the destructive path, and a stem that has no private state of its own is
// never one rm removes.
func TestRmNeverReachesTheProfilesDirForAStemWithoutState(t *testing.T) {
	for _, stem := range []string{"", "."} {
		l := storeTestLauncher(t, "work", "type=apikey\napi_key=k\n", `{"env":{}}`)
		settings := filepath.Join(l.profileDirs, "work", "settings.profile.json")
		conf := filepath.Join(l.dir, stem+".conf")
		if err := os.WriteFile(conf, []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		answerRmPrompt(t, "y\n")
		msg, rc := rmStderr(t, l, stem)
		if rc == 0 {
			t.Fatalf("stem %q: rm must refuse, not remove (printed %q)", stem, msg)
		}
		if _, err := os.Stat(settings); err != nil {
			t.Fatalf("stem %q: rm removed a profile's private state: %v", stem, err)
		}
		if _, err := os.Stat(conf); err != nil {
			t.Fatalf("stem %q: rm removed the conf it refused: %v", stem, err)
		}
	}
}

// GH-915: dispatch discounted a `--` wherever it stood, while rm and mv only
// consume a leading one, so `ccmorph rm work --` deleted work. Only the leading
// separator is the command's; a trailing one is an extra word.
func TestRmAndMvTakeOnlyALeadingSeparator(t *testing.T) {
	stubKeychain(t)
	for _, argv := range [][]string{
		{"rm", "work", "--"},
		{"rm", "--", "work", "--"},
		{"rm", "work", "--", "x"},
		{"mv", "work", "b", "--"},
		{"mv", "--", "work", "b", "--"},
	} {
		l := storeTestLauncher(t, "work", "type=apikey\napi_key=k\n", `{"env":{}}`)
		answerRmPrompt(t, "y\n")
		out, rc := readerOutput(t, func() int { return l.dispatch(argv) })
		if rc != 2 || !strings.Contains(out, "unexpected argument") {
			t.Fatalf("%q: want exit 2 and an unexpected-argument line, got %d %q", argv, rc, out)
		}
		if _, err := os.Stat(filepath.Join(l.dir, "work.conf")); err != nil {
			t.Fatalf("%q: the refused command touched work.conf: %v", argv, err)
		}
		if _, err := os.Stat(filepath.Join(l.dir, "b.conf")); err == nil {
			t.Fatalf("%q: the refused mv wrote b.conf", argv)
		}
	}
}

// GH-915: a stem starting with '.' names no profile's private state — the
// validator never allowed one — and profiles/.rc-bridge is shared Remote
// Control state. rm and mv must refuse it before the destructive path.
func TestRmLeavesSharedDotStateAlone(t *testing.T) {
	stubKeychain(t)
	for _, stem := range []string{".rc-bridge", ".adapter-cache"} {
		l := storeTestLauncher(t, "work", "type=apikey\napi_key=k\n", `{"env":{}}`)
		t.Setenv("CCMORPH_CONTEXT_LOCKED", lockKey(stem))
		shared := filepath.Join(l.profileDirs, stem, "hosted.json")
		if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shared, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		conf := filepath.Join(l.dir, stem+".conf")
		if err := os.WriteFile(conf, []byte("type=apikey\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		answerRmPrompt(t, "y\n")
		msg, rc := rmStderr(t, l, stem)
		if rc == 0 {
			t.Fatalf("stem %q: rm must refuse (printed %q)", stem, msg)
		}
		if _, err := os.Stat(shared); err != nil {
			t.Fatalf("stem %q: rm removed shared state: %v", stem, err)
		}
		if rc := l.mv([]string{stem, "fixed"}); rc == 0 {
			t.Fatalf("stem %q: mv must refuse", stem)
		}
		if _, err := os.Stat(shared); err != nil {
			t.Fatalf("stem %q: mv moved shared state: %v", stem, err)
		}
	}
}

// GH-915: the file-only repair for a stem without state of its own must run
// as printed under any state root: a relative root that starts with '-' read
// as an option to rm, and a root holding a space or quote must stay one word.
func TestFileOnlyRepairRunsUnderAnyStateRoot(t *testing.T) {
	for _, root := range []string{"-state", "my state", "it's"} {
		base := t.TempDir()
		t.Chdir(base)
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		conf := filepath.Join(root, ".conf")
		if err := os.WriteFile(conf, []byte("type=apikey\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l := &launcher{dir: root, profileDirs: filepath.Join(root, "profiles")}
		hint := l.repair("", errors.New("x"))
		_, cmd, ok := strings.Cut(hint, "or delete that file: ")
		if !ok || !strings.HasPrefix(cmd, "rm -- ") {
			t.Fatalf("root %q: the hint must end option parsing before the path: %q", root, hint)
		}
		if out, err := exec.Command("sh", "-c", cmd).CombinedOutput(); err != nil {
			t.Fatalf("root %q: the printed command failed: %q: %v %s", root, cmd, err, out)
		}
		if _, err := os.Lstat(conf); !os.IsNotExist(err) {
			t.Fatalf("root %q: the printed command left the conf: %v", root, err)
		}
	}
}

// GH-551: rm's case-twin guard asked a reader that filtered candidates through
// ValidName, so a legacy-length twin was invisible and the refusal fell through
// to the leftover-state branch — on a volume that ignores letter case, the one
// that offers to remove the real profile's private state. The twin is one rm
// can address, whatever its length.
func TestRmRefusesACaseTwinOfTheLegacyLength(t *testing.T) {
	state, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	l := &launcher{dir: state, profileDirs: filepath.Join(home, ".claude")}
	twin := strings.Repeat("a", 210)
	conf := filepath.Join(state, twin+".conf")
	if err := os.WriteFile(conf, []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The twin's private state, so a case-insensitive volume takes the path the
	// guard exists to close.
	if err := os.MkdirAll(filepath.Join(l.profileDirs, twin), 0o755); err != nil {
		t.Fatal(err)
	}
	asked := strings.Repeat("A", 210)
	// The lock re-exec would start ccmorph-core; being already the locked
	// child is what a test of the refusal itself needs.
	t.Setenv("CCMORPH_CONTEXT_LOCKED", asked)
	// The answer is held for the name gate too: with no stdin the prompt's
	// own EOF refusal could stand in for the validation refusal (#724 gate).
	// With the Yes held, only the case-twin guard can refuse this rm.
	answerRmPrompt(t, "y\n")
	msg, rc := rmStderr(t, l, asked)
	if rc != 1 {
		t.Fatalf("the case twin must be refused, rc %d: %s", rc, msg)
	}
	if !strings.Contains(msg, "Did you mean '"+twin+"'") {
		t.Fatalf("the refusal must name the legacy-length twin: %s", msg)
	}
	if _, err := os.Stat(conf); err != nil {
		t.Fatalf("the twin's conf must stay: %v", err)
	}
}

// #562, pinned before cli's sameFile and the shim's merged under util/paths:
// keepHistory's "a native link to the same file (or a dangling one) gives way"
// is the one caller that needs the follow — a symlink at the destination is
// the file it points at. A link to another file, or a real file already there,
// is not the same file: the history stays and the profile is kept.
func TestKeepHistoryGivesWayOnlyToALinkToTheSameFile(t *testing.T) {
	for _, c := range []struct {
		name string
		at   string // what sits at the destination: a link to the same file, to another, to nothing, or a real file
		want bool
	}{
		{"a native link to the same file gives way", "same", true},
		{"a dangling native link gives way", "dangling", true},
		{"a native link to another file does not", "other", false},
		{"a real file at the destination does not", "file", false},
	} {
		home := t.TempDir()
		from := filepath.Join(home, "from")
		to := filepath.Join(home, "to")
		for _, d := range []string{filepath.Join(from, "projects", "p"), filepath.Join(to, "projects", "p")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		f := filepath.Join(from, "projects", "p", "s.jsonl")
		if err := os.WriteFile(f, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		at := filepath.Join(to, "projects", "p", "s.jsonl")
		switch c.at {
		case "same":
			if err := os.Symlink(f, at); err != nil {
				t.Fatal(err)
			}
		case "dangling":
			if err := os.Symlink(filepath.Join(to, "nowhere"), at); err != nil {
				t.Fatal(err)
			}
		case "other":
			other := filepath.Join(to, "projects", "p", "other.jsonl")
			if err := os.WriteFile(other, []byte("keep\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, at); err != nil {
				t.Fatal(err)
			}
		case "file":
			if err := os.WriteFile(at, []byte("keep\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := keepHistory(from, to); got != c.want {
			t.Errorf("%s: keepHistory = %t, want %t", c.name, got, c.want)
			continue
		}
		if c.want {
			if fi, err := os.Lstat(at); err != nil || fi.Mode()&os.ModeSymlink != 0 {
				t.Errorf("%s: the history file did not land on the link's name: %v", c.name, err)
			}
			continue
		}
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s: a history file that cannot land must stay: %v", c.name, err)
		}
	}
}

// GH-551: the clear compares the active file's own content, so removing a
// profile that is not the default leaves the default naming another profile
// exactly as it was.
func TestRmLeavesAnotherProfilesDefaultAlone(t *testing.T) {
	state, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	stubKeychain(t)
	l := &launcher{dir: state, profileDirs: filepath.Join(home, ".claude")}
	name := strings.Repeat("n", profile.MaxNameLen+1)
	for _, n := range []string{name, "work"} {
		if err := os.WriteFile(filepath.Join(state, n+".conf"), []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	active := filepath.Join(state, "active")
	if err := os.WriteFile(active, []byte("work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The lock re-exec would start ccmorph-core; being already the locked
	// child is what a test of the removal itself needs.
	t.Setenv("CCMORPH_CONTEXT_LOCKED", name)
	answerRmPrompt(t, "y\n")
	msg, rc := rmStderr(t, l, name)
	if rc != 0 {
		t.Fatalf("rm refused the %d-byte profile: rc %d: %s", len(name), rc, msg)
	}
	if b, err := os.ReadFile(active); err != nil || string(b) != "work\n" {
		t.Fatalf("removing a profile that is not the default changed the active file: %q, %v", b, err)
	}
	if strings.Contains(msg, "default profile removed") {
		t.Fatalf("rm must not report clearing a default it left alone: %s", msg)
	}
}

// rmOutput runs rm for one name with a piped answer and returns its stdout,
// stderr and status.
func rmOutput(t *testing.T, l *launcher, name, answer string) (string, string, int) {
	t.Helper()
	answerRmPrompt(t, answer)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	out, rc := captureStdout(t, func() int { return l.rm([]string{name}) })
	os.Stderr = old
	w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return out, string(b), rc
}

// GH-971: removing the last profile printed "set one: ccmorph use <profile>"
// with no profile left to set, directly above the listing's own "No profiles
// yet — run: ccmorph add <name>". A home with no conf is repairable one way,
// and the removal summary now names that way alone.
func TestRmNamesTheWayOnWhenTheLastProfileGoes(t *testing.T) {
	// remaining names the confs still on disk after the removal, and active
	// the default before it ("" for none).
	for _, c := range []struct {
		name            string
		confs, active   []string
		removed, answer string
		add, use        bool
	}{
		{"the last profile was the default", []string{"work"}, []string{"work"}, "work", "y\n", true, false},
		{"the last profile was not the default", []string{"work"}, nil, "work", "y\n", true, false},
		{"another profile remains and it was the default", []string{"work", "home"}, []string{"work"}, "work", "y\n", false, true},
		{"another profile remains and it was not the default", []string{"work", "home"}, []string{"home"}, "work", "y\n", false, false},
		{"only a skipped conf remains after the default", []string{"work"}, []string{"work"}, "work", "y\n", false, true},
		{"the removal is declined", []string{"work"}, []string{"work"}, "work", "n\n", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			state, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			stubKeychain(t)
			l := &launcher{dir: state, profileDirs: filepath.Join(home, ".claude")}
			for _, n := range c.confs {
				if err := os.WriteFile(filepath.Join(state, n+".conf"), []byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// A conf no listing can load: its name is past the limit, so it is
			// skipped as a profile while its .conf still marks a non-empty home.
			if c.name == "only a skipped conf remains after the default" {
				if err := os.WriteFile(filepath.Join(state, strings.Repeat("n", profile.MaxNameLen+1)+".conf"),
					[]byte("type=apikey\napi_key=k\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if len(c.active) > 0 {
				if err := os.WriteFile(filepath.Join(state, "active"), []byte(c.active[0]+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CCMORPH_CONTEXT_LOCKED", c.removed)
			out, stderr, rc := rmOutput(t, l, c.removed, c.answer)
			wantRC := 0
			if c.answer == "n\n" {
				wantRC = 1 // a decline is not a removal
			}
			if rc != wantRC {
				t.Fatalf("rc %d, want %d: %s", rc, wantRC, stderr)
			}
			gotAdd := strings.Contains(out, "No profiles yet — run: ccmorph add <name>")
			gotUse := strings.Contains(stderr, "default profile removed — set one: ccmorph use <profile>")
			if gotAdd != c.add || gotUse != c.use {
				t.Fatalf("add hint %v (want %v), use hint %v (want %v)\nstdout: %q\nstderr: %q",
					gotAdd, c.add, gotUse, c.use, out, stderr)
			}
			if c.add {
				// The removal's own line comes first; the repair is last.
				lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
				if lines[0] != "Removed "+c.removed || lines[len(lines)-1] != noProfilesMsg {
					t.Fatalf("removal summary = %q", lines)
				}
			}
			if c.answer == "n\n" {
				if _, err := os.Stat(filepath.Join(state, c.removed+".conf")); err != nil {
					t.Fatalf("a declined removal removed the profile: %v", err)
				}
			}
		})
	}
}

// mvOut runs mv in-process with stdout and stderr captured, the way a person
// sees them, so a test can tell "Renamed" from a refusal.
func mvOut(t *testing.T, l *launcher, from, to string) (string, string, int) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	ro, wo, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	re, we, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wo, we
	rc := l.mv([]string{from, to})
	wo.Close()
	we.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	ob, err := io.ReadAll(ro)
	if err != nil {
		t.Fatal(err)
	}
	eb, err := io.ReadAll(re)
	if err != nil {
		t.Fatal(err)
	}
	return string(ob), string(eb), rc
}

// mvFixture seeds one profile with everything mv carries: conf, profile dir,
// bridge handle, and the default.
func mvFixture(t *testing.T) (*launcher, string) {
	t.Helper()
	state, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	stubKeychain(t)
	l := &launcher{dir: state, profileDirs: filepath.Join(home, ".claude") + string(filepath.Separator)}
	if err := os.WriteFile(l.conf("a"), []byte("type=sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(l.profileDirs, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "auth"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "auth", ".a.bridge"), []byte("handle"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "active"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Already inside the two-name context lock: the re-exec would start a core.
	t.Setenv("CCMORPH_CONTEXT_LOCKED", lockKey("a", "b"))
	return l, state
}

// GH-1194: mv must move the Claude Code sign-in item with the profile — on
// the two profiles' live locks, before the first filesystem rename, hashed
// from the same config-dir spelling the launch hands its session. On a
// refusal nothing moves at all, and a later disk failure runs the keychain
// undo. The seam stands in for the macOS move so the order is checked off a
// Mac too; tests/mv_signin_test.py drives the real keychain on one.
func TestMvSigninMovesOnBothLiveLocksBeforeTheFirstRename(t *testing.T) {
	l, _ := mvFixture(t)
	restore := paths.SetLockWait(20 * 1000 * 1000)
	defer restore()
	seen := map[string]bool{}
	committed, undone := false, false
	l.signinMove = func(oldDir, newDir string) (func(), func() error, error) {
		seen["oldDir"] = oldDir == profile.ConfigDir(l.profileDirs, "a")
		seen["newDir"] = newDir == profile.ConfigDir(l.profileDirs, "b")
		seen["conf-moves-after"] = paths.Lexists(l.conf("a"))
		seen["dir-moves-after"] = paths.Lexists(filepath.Join(l.profileDirs, "a"))
		for _, who := range []string{"a", "b"} {
			p := paths.LiveLockPath(l.profileDirs, who)
			f, err := os.OpenFile(p, os.O_RDONLY, 0)
			if err != nil {
				continue
			}
			seen["held-"+who] = !paths.FlockWithin(f, syscall.LOCK_EX|syscall.LOCK_NB)
			f.Close()
		}
		return func() { committed = true }, func() error { undone = true; return nil }, nil
	}
	stdout, stderr, rc := mvOut(t, l, "a", "b")
	if rc != 0 {
		t.Fatalf("mv failed: %s %s", stdout, stderr)
	}
	for want, got := range map[string]bool{
		"oldDir": true, "newDir": true, "conf-moves-after": true, "dir-moves-after": true,
		"held-a": true, "held-b": true,
	} {
		if seen[want] != got {
			t.Fatalf("%s: got %v (seen %v)", want, seen[want], seen)
		}
	}
	if !committed || undone {
		t.Fatalf("a landed rename commits the sign-in move (commit %v, undo %v)", committed, undone)
	}
	if !strings.Contains(stdout, "Renamed") || !paths.Lexists(l.conf("b")) {
		t.Fatalf("the rename did not land: %s", stdout)
	}
	// The locks were closed, never unlinked: the files are there and takeable.
	for _, who := range []string{"a", "b"} {
		p := paths.LiveLockPath(l.profileDirs, who)
		if !paths.Lexists(p) {
			t.Fatalf("mv unlinked the live lock %s", p)
		}
		f, err := os.OpenFile(p, os.O_RDONLY, 0)
		if err != nil {
			continue // removed between the checks: it was never held by anyone else
		}
		if !paths.FlockWithin(f, syscall.LOCK_EX|syscall.LOCK_NB) {
			f.Close()
			t.Fatalf("mv still holds %s after returning", p)
		}
		f.Close()
	}
}

// GH-1194: a sign-in move that refuses (locked keychain, ambiguous search,
// occupied destination) leaves every file exactly where it was — conf,
// profile dir, bridge handle, default — and says why.
func TestMvSigninRefusalLeavesEveryFileAsItWas(t *testing.T) {
	l, state := mvFixture(t)
	restore := paths.SetLockWait(20 * 1000 * 1000)
	defer restore()
	l.signinMove = func(oldDir, newDir string) (func(), func() error, error) {
		return nil, nil, errors.New("SecKeychainItemModifyAttributesAndData: OSStatus -25293")
	}
	stdout, stderr, rc := mvOut(t, l, "a", "b")
	if rc == 0 || strings.Contains(stdout, "Renamed") {
		t.Fatalf("a refused sign-in move must not report success: %d, %s", rc, stdout)
	}
	if !strings.Contains(stderr, "OSStatus -25293") {
		t.Fatalf("the refusal must name its reason: %s", stderr)
	}
	if !paths.Lexists(l.conf("a")) || paths.Lexists(l.conf("b")) {
		t.Fatal("the conf moved despite the refusal")
	}
	if !paths.Lexists(filepath.Join(l.profileDirs, "a")) || paths.Lexists(filepath.Join(l.profileDirs, "b")) {
		t.Fatal("the profile directory moved despite the refusal")
	}
	if !paths.Lexists(filepath.Join(state, "auth", ".a.bridge")) {
		t.Fatal("the bridge handle moved despite the refusal")
	}
	if got, _ := l.readActiveFile(); got != "a" {
		t.Fatalf("the default is now %q", got)
	}
}

// GH-1194: a disk move that fails after the service change runs the keychain
// undo and puts conf, profile dir, bridge handle and default back under the
// old name; when the undo itself fails, mv names that state as unrestorable
// and still never echoes the item's payload.
func TestMvSigninUndoRunsAfterAFailedDiskMove(t *testing.T) {
	for _, undoFails := range []bool{false, true} {
		l, state := mvFixture(t)
		restore := paths.SetLockWait(20 * 1000 * 1000)
		secret := "SECRET-never-echoed-0e8f21"
		if err := os.WriteFile(filepath.Join(l.profileDirs, "a", ".credentials.json"), []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		committed, undone := false, false
		l.signinMove = func(oldDir, newDir string) (func(), func() error, error) {
			return func() { committed = true },
				func() error {
					undone = true
					if undoFails {
						return errors.New("SecKeychainItemModifyAttributesAndData: OSStatus -25293")
					}
					return nil
				}, nil
		}
		// The conf rename is the first write into the state directory; with
		// the directory read-only it fails right after the sign-in moved.
		if err := os.Chmod(state, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(state, 0o700); restore() })
		stdout, stderr, rc := mvOut(t, l, "a", "b")
		if rc == 0 || strings.Contains(stdout, "Renamed") {
			t.Fatalf("mv reported success over a failed rename (undoFails %v): %s %s", undoFails, stdout, stderr)
		}
		if !undone || committed {
			t.Fatalf("the keychain undo must run after a failed disk move (undo %v, commit %v)", undone, committed)
		}
		if !paths.Lexists(filepath.Join(l.profileDirs, "a", ".credentials.json")) {
			t.Fatal("the profile directory was not restored under the old name")
		}
		if strings.Contains(stdout+stderr, secret) {
			t.Fatal("mv echoed a credential payload")
		}
		if undoFails {
			if !strings.Contains(stderr, "the sign-in item") {
				t.Fatalf("the refusal must name the state it could not restore: %s", stderr)
			}
		} else if !paths.Lexists(l.conf("a")) {
			t.Fatal("the conf was not restored under the old name")
		}
	}
}

// GH-1194: a session on either name is the reason mv waits for the live
// locks; a held one is a refusal taken before the sign-in is touched.
func TestMvRefusesWhileASessionHoldsEitherLiveLock(t *testing.T) {
	for _, who := range []string{"a", "b"} {
		l, _ := mvFixture(t)
		restore := paths.SetLockWait(20 * 1000 * 1000)
		caller := filepath.Dir(paths.LiveLockPath(l.profileDirs, who))
		holder, err := paths.TakeLive(paths.LiveLockPath(l.profileDirs, who), syscall.LOCK_EX, nil, nil)
		if err != nil {
			t.Fatalf("seating the holder for %s: %v", who, err)
		}
		called := false
		l.signinMove = func(oldDir, newDir string) (func(), func() error, error) {
			called = true
			return nil, nil, nil
		}
		stdout, stderr, rc := mvOut(t, l, "a", "b")
		holder.Close()
		restore()
		if rc == 0 || called || strings.Contains(stdout, "Renamed") {
			t.Fatalf("mv moved a profile whose live lock %s holds: rc %d, sign-in touched %v", who, rc, called)
		}
		if !strings.Contains(stderr, "'"+who+"'") || !strings.Contains(stderr, caller) {
			t.Fatalf("the refusal must name the held lock and its holder: %s", stderr)
		}
	}
}
