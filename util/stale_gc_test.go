package util

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// gc-stale reaps what a killed launch left behind: the relay of a launcher
// that is gone, a session env file a TERM orphaned in the moment between
// writing it and starting claude (the signal path exits past the backstop
// defer), and a private view whose claude died without its helper's defer —
// a SIGKILL skips that defer, and the view holds the session's real
// transcripts, from TMPDIR and the state run dir alike (#142, #166). What is
// under a minute old, or owned by a live process, stays: a live private
// session's view lives as long as its claude runs, however old it is — and
// the process holding the owner pid must still be that claude, not any number
// that answers kill: the OS recycles a dead pid's number to a later process,
// which answers kill(pid, 0) just the same (#189), and a word in its command
// line cannot tell the two apart, since a grep, an editor or another Claude
// Code session all name claude (#206). Only when it started can, and by the
// kernel's own mark of that start, kept beside the record: a record's mtime is
// a filesystem's clock read against the kernel's, two clocks nothing keeps in
// step, so the sweep knows the claude by the mark, never by a clock (#218).
func TestGCReapsWhatAKilledLaunchLeaves(t *testing.T) {
	t.Parallel()
	// The recycled pid is a live same-user process that now holds the dead
	// claude's number, and its command line names claude: the #189 check
	// spared every such process, so the stand-in is the one that fooled it —
	// a grep over notes, with sleep reading only its count from argv (#206).
	recycled := exec.Command("/bin/sleep", "30")
	recycled.Args = []string{"grep -r claude /Users/someone/notes", "30"}
	if recycled.Start() != nil {
		t.Fatal("could not start the recycled-pid stand-in")
	}
	defer func() { recycled.Process.Kill(); recycled.Wait() }()
	claude := exec.Command("/bin/sleep", "30")
	claude.Args[0] = "claude"
	if claude.Start() != nil {
		t.Fatal("could not start the claude stand-in")
	}
	defer func() { claude.Process.Kill(); claude.Wait() }()
	// A living claude the sweep must not know by its command line: the launch
	// resolves claude by a path and argv may spell it any way, so this one
	// names no claude at all. Only the record, written the moment it started,
	// says it is the claude that runs from its view (#206).
	script := exec.Command("/bin/sleep", "30")
	script.Args = []string{"node /opt/tools/cc/cli.js", "30"}
	if script.Start() != nil {
		t.Fatal("could not start the script-claude stand-in")
	}
	defer func() { script.Process.Kill(); script.Wait() }()
	// A view's record is joined by the kernel's mark of when its claude
	// started (#218): a process that is not the holder stands in for the dead
	// claude's mark.
	mark := func(pid int) string {
		s, ok := proc.StartToken(pid)
		if !ok {
			t.Fatalf("no start mark for pid %d", pid)
		}
		return s
	}
	self := mark(os.Getpid())
	// When a precompiled shard binary starts and spawns recycled within the same
	// kernel clock tick (10 ms Linux jiffy), both share one start token; pick a
	// distinct token so the dead-owner mark never matches the recycled holder.
	deadMark := self
	if deadMark == mark(recycled.Process.Pid) {
		deadMark = "1.000000"
	}

	root := t.TempDir()
	state, tmp := filepath.Join(root, "state"), filepath.Join(root, "tmp")
	os.MkdirAll(filepath.Join(state, "run"), 0o700)
	os.MkdirAll(tmp, 0o700)
	past := time.Now().Add(-2 * time.Minute)
	dead := filepath.Join(state, ".reswitch.999999.1.2")
	// This process's own relay names a launch that just happened: a launcher
	// runs before the launch it hands off, so its start is older than the
	// name's clock, and its queued switch stays.
	mine := filepath.Join(state, ".reswitch."+strconv.Itoa(os.Getpid())+"."+strconv.FormatInt(time.Now().Unix(), 10)+"_000000.2")
	// A relay under a recycled launcher pid: the name says the launch happened
	// at the epoch and the sleep holding the number started since, so the pid
	// answers kill while it is not the launcher (#206).
	recycledRelay := filepath.Join(state, ".reswitch."+strconv.Itoa(recycled.Process.Pid)+".1_000000.2")
	young := filepath.Join(state, ".reswitch.999998.1.2")
	staleTmp := filepath.Join(tmp, "ccmorph-session-env.999999")
	staleRun := filepath.Join(state, "run", "ccmorph-session-env.999998")
	fresh := filepath.Join(tmp, "ccmorph-session-env.42")
	for _, f := range []string{dead, mine, recycledRelay, young, staleTmp, staleRun, fresh} {
		os.WriteFile(f, nil, 0o600)
	}
	for _, f := range []string{dead, mine, recycledRelay, staleTmp, staleRun} {
		os.Chtimes(f, past, past)
	}
	// A private view is a dir whose owner record names the claude that ran
	// from it. A dead owner's view goes once a minute old, from either root,
	// and so does one whose owner pid another process now holds — kill alone
	// cannot tell a recycled number from the claude it replaced; a live
	// claude's stays however old the view is; one with no owner record — a
	// session from a build older than the record, or one whose record failed
	// to write — is never reaped on age alone: its transcripts age while
	// claude idles, so age cannot tell it from a dead session's.
	view := func(dir, name, owner, start string) string {
		d := filepath.Join(dir, name)
		os.MkdirAll(d, 0o700)
		if owner != "" {
			os.WriteFile(filepath.Join(d, paths.PrivateOwner), []byte(owner), 0o600)
		}
		if start != "" {
			os.WriteFile(filepath.Join(d, paths.PrivateOwnerStart), []byte(start), 0o600)
		}
		return d
	}
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	deadViewTmp := view(tmp, "ccmorph-private.1", "999997", "")
	deadViewRun := view(filepath.Join(state, "run"), "ccmorph-private.2", "999996", "")
	recycledView := view(tmp, "ccmorph-private.3", strconv.Itoa(recycled.Process.Pid), deadMark)
	claudeView := view(tmp, "ccmorph-private.4", strconv.Itoa(claude.Process.Pid), mark(claude.Process.Pid))
	youngView := view(filepath.Join(state, "run"), "ccmorph-private.5", "999995", "")
	noOwner := view(filepath.Join(state, "run"), "ccmorph-private.6", "", "")
	scriptView := view(tmp, "ccmorph-private.7", strconv.Itoa(script.Process.Pid), mark(script.Process.Pid))
	// GH-218: the record's mtime is the filesystem's clock and the holder's
	// start the kernel's, and nothing keeps the two in step: a lagging state
	// or tmp filesystem, or a wall clock stepped after boot, makes the live
	// claude read as started after its own record. Identity is the kernel's
	// start mark, so a record two minutes behind its live claude, which
	// 7efe85a reaped, stays.
	skewedView := view(tmp, "ccmorph-private.8", strconv.Itoa(claude.Process.Pid), mark(claude.Process.Pid))
	// A record from a build older than the mark names its pid alone: with no
	// mark, a start that reads two minutes past the record is cannot-tell, so
	// the view stays while the pid lives (#218).
	legacyView := view(tmp, "ccmorph-private.10", strconv.Itoa(claude.Process.Pid), "")
	// A recycled pid whose record reads newer than its holder's start, so
	// that no clock could call the holder later, is still not the claude: the
	// marks differ, and the view goes (#218).
	lateView := view(tmp, "ccmorph-private.9", strconv.Itoa(recycled.Process.Pid), deadMark)
	// An owner kill(2) answers EPERM for may be a live session in another
	// sandbox: its view stays, as any cannot-tell does (#189). Only a runner
	// where pid 1 is another user's can show it.
	unsignalled := view(tmp, "ccmorph-private.11", "1", self)
	os.Chtimes(unsignalled, ancient, ancient)
	late := time.Now().Add(-time.Hour)
	for _, d := range []string{deadViewTmp, deadViewRun, recycledView, skewedView, legacyView} {
		os.Chtimes(d, past, past)
	}
	os.Chtimes(lateView, late, late)
	// The recycled view's record predates the process that now holds the
	// number, as every record does for a pid the OS recycled: it was written
	// the moment the dead claude started.
	os.Chtimes(filepath.Join(recycledView, paths.PrivateOwner), ancient, ancient)
	// The live claude's records read two minutes behind its start, the shape
	// a lagging filesystem gives them.
	os.Chtimes(filepath.Join(skewedView, paths.PrivateOwner), past, past)
	os.Chtimes(filepath.Join(legacyView, paths.PrivateOwner), past, past)
	os.Chtimes(claudeView, ancient, ancient)
	os.Chtimes(scriptView, ancient, ancient)
	os.Chtimes(noOwner, ancient, ancient)
	GCStale(state, filepath.Join(root, "profiles"), tmp, nil)
	for _, f := range []string{mine, young, fresh, claudeView, scriptView,
		youngView, noOwner, skewedView, legacyView} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("%s must stay (live or unknown owner, or under a minute old)", f)
		}
	}
	for _, f := range []string{dead, recycledRelay, staleTmp, staleRun} {
		if _, err := os.Stat(f); err == nil {
			t.Fatalf("%s must go: a killed launch left it behind", f)
		}
	}
	if _, err := os.Stat(unsignalled); err != nil && syscall.Kill(1, 0) == syscall.EPERM {
		t.Fatal("a view whose owner cannot be signalled was reaped on a guess")
	}
	for _, d := range []string{deadViewTmp, deadViewRun, recycledView, lateView} {
		if _, err := os.Stat(d); err == nil {
			t.Fatalf("%s must go: the claude that ran from it is gone, its pid dead or held by another process", d)
		}
	}
}

// A session-end record — the id of a session that just ended, read once by its
// launcher for the resume hint — is reaped by gc-stale once it is a minute
// old: a record that old belongs to a launcher that died before it could read
// it (#285). The record names the claude that ended, not its launcher, and the
// OS may since have handed that number to a live process, so the sweep never
// asks the number — only age decides, unlike a relay's or a view's, whose
// owner the sweep must still prove gone. What is under a minute old stays:
// its launcher may still be between its claude's exit and its read.
func TestGCReapsAStaleSessionEndRecord(t *testing.T) {
	t.Parallel()
	// The number the stale record names is held by a live process by now —
	// the OS recycled the ended claude's pid — so a sweep that asked it would
	// keep the record forever.
	recycled := exec.Command("/bin/sleep", "30")
	recycled.Args = []string{"grep -r claude /Users/someone/notes", "30"}
	if recycled.Start() != nil {
		t.Fatal("could not start the recycled-pid stand-in")
	}
	defer func() { recycled.Process.Kill(); recycled.Wait() }()
	root := t.TempDir()
	state, tmp := filepath.Join(root, "state"), filepath.Join(root, "tmp")
	os.MkdirAll(filepath.Join(state, "run"), 0o700)
	os.MkdirAll(tmp, 0o700)
	past := time.Now().Add(-2 * time.Minute)
	stale := filepath.Join(tmp, "ccmorph-session-end."+strconv.Itoa(recycled.Process.Pid))
	fresh := filepath.Join(tmp, "ccmorph-session-end.42")
	for _, f := range []string{stale, fresh} {
		os.WriteFile(f, []byte("sid-285"), 0o600)
	}
	os.Chtimes(stale, past, past)
	GCStale(state, filepath.Join(root, "profiles"), tmp, nil)
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("%s must stay: its launcher has yet to read it", fresh)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatalf("%s must go: its launcher died before it could read it", stale)
	}
}

func TestGCReapsOnlyOrphanedRefreshScratch(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "ccmorph-refresh-old")
	fresh := filepath.Join(root, "ccmorph-refresh-new")
	live := filepath.Join(root, "ccmorph-refresh-live")
	for _, d := range []string{stale, fresh, live} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "config.yaml"), []byte("host: \"127.0.0.1\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Minute)
	for _, d := range []string{stale, live} {
		if err := os.Chtimes(d, past, past); err != nil {
			t.Fatal(err)
		}
	}
	orig := gcProcessScan
	t.Cleanup(func() { gcProcessScan = orig })
	gcProcessScan = func(context.Context, []string, ...string) ([]byte, bool, error) {
		return []byte("cliproxyapi -refresh -config " + filepath.Join(live, "config.yaml")), false, nil
	}
	GCStale(root, root, root, nil)
	for _, d := range []string{fresh, live} {
		if _, err := os.Stat(filepath.Join(d, "config.yaml")); err != nil {
			t.Errorf("refresh config in %s was not kept: %v", d, err)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("orphaned refresh dir %s should be removed, stat error: %v", stale, err)
	}
}

// #852: GCStale's relay and overlay sweeps glob the state and profiles roots,
// which are user-settable (CCMORPH_STATE_DIR, XDG_CONFIG_HOME) and must stay
// literal. A root with an unclosed `[` made both joined patterns invalid, the
// ignored errors enumerated nothing, and the credential-carrying overlays the
// comment says go after 12h were kept indefinitely.
func TestGCStaleSweepsUnderABracketedRoot(t *testing.T) {
	// This test is about the bracketed roots reaching the globs, not ps: the
	// sweep's one process scan is answered here, in-process, so a ps that
	// outlasts gcScanLimit on a loaded host cannot keep the stale overlay for
	// a reason the test does not witness (#1414).
	orig := gcProcessScan
	gcProcessScan = func(context.Context, []string, ...string) ([]byte, bool, error) { return nil, false, nil }
	t.Cleanup(func() { gcProcessScan = orig })
	root := t.TempDir()
	state := filepath.Join(root, "state[6")
	profiles := filepath.Join(root, "profiles[6")
	tmp := filepath.Join(root, "tmp")
	for _, d := range []string{state, tmp, filepath.Join(profiles, "demo", "cache")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	deadRelay := filepath.Join(state, ".reswitch.999999.1.2") // launcher pid long gone
	youngRelay := filepath.Join(state, ".reswitch.999998.1.2")
	staleOverlay := filepath.Join(profiles, "demo", "cache", "launch-settings.dead")
	freshOverlay := filepath.Join(profiles, "demo", "cache", "launch-settings.live")
	for _, f := range []string{deadRelay, youngRelay, staleOverlay, freshOverlay} {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(deadRelay, past, past); err != nil {
		t.Fatal(err)
	}
	longAgo := time.Now().Add(-13 * time.Hour)
	if err := os.Chtimes(staleOverlay, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}
	GCStale(state, profiles, tmp, nil)
	if _, err := os.Stat(deadRelay); err == nil {
		t.Error("the dead launcher's relay survived under a root holding `[`")
	}
	if _, err := os.Stat(staleOverlay); err == nil {
		t.Error("the 13h-old overlay survived under a root holding `[`")
	}
	for _, keep := range []string{youngRelay, freshOverlay} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("live state was reaped: %s", keep)
		}
	}
}
