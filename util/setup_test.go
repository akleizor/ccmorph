package util

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// ~/.claude is Claude Code's: provisioning links the shared layer into the
// profile and creates the shared dirs, but never changes that directory's mode.
func TestSetupProfileLeavesTheNativeClaudeDirModeAlone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	native := filepath.Join(home, ".claude")
	os.Mkdir(native, 0o755)
	os.Chmod(native, 0o755)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	os.MkdirAll(profiles, 0o700)
	var errs []string
	if !SetupProfile(profiles, "demo", "apikey", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("setup failed: %v", errs)
	}
	if fi, _ := os.Stat(native); fi.Mode().Perm() != 0o755 {
		t.Errorf("native dir mode = %o", fi.Mode().Perm())
	}
	if fi, err := os.Lstat(filepath.Join(profiles, "demo/skills")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("skills must link to the shared layer: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(profiles, "demo")); fi.Mode().Perm() != 0o700 {
		t.Errorf("profile dir mode = %o", fi.Mode().Perm())
	}
	if !ProfileOK(profiles, "demo") {
		t.Error("a provisioned profile must pass the fast path")
	}
}

// secondFS returns a fresh directory on a filesystem other than base's, so a
// test can put the shared store behind a volume boundary the way #177's
// machine does (~/.claude/projects is a link at another disk). It tries
// $CCMORPH_TEST_SECOND_FS, then /dev/shm and the mounted volumes. A machine
// with no second filesystem the test may write returns "" and the store stays
// on base's filesystem: the copy path is the same either way, only a rename
// would notice the boundary.
func secondFS(t *testing.T, base string) string {
	t.Helper()
	dev := func(p string) uint64 {
		fi, err := os.Stat(p)
		if err != nil {
			return 0
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return uint64(st.Dev)
		}
		return 0
	}
	try := func(dir string) string {
		if dir == "" || dev(dir) == 0 || dev(dir) == dev(base) {
			return ""
		}
		d, err := os.MkdirTemp(dir, "ccmorph-second-fs.")
		if err != nil {
			return ""
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	if v := os.Getenv("CCMORPH_TEST_SECOND_FS"); v != "" {
		if d := try(v); d != "" {
			return d
		}
	}
	cands := []string{"/dev/shm"}
	if vols, err := os.ReadDir("/Volumes"); err == nil {
		for _, v := range vols {
			cands = append(cands, filepath.Join("/Volumes", v.Name(), "cache"), filepath.Join("/Volumes", v.Name()))
		}
	}
	for _, c := range cands {
		if d := try(c); d != "" {
			return d
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatal("CI must give this test a second filesystem, or the cross-volume path goes untested")
	}
	return ""
}

func inodeOf(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("no stat for " + p)
	}
	return st.Ino
}

// hrec is one prompt-history record: a display text and its millisecond
// timestamp, the field Claude Code orders history by.
func hrec(ms int64, display string) string {
	return fmt.Sprintf("{\"display\":%q,\"pastedContents\":{},\"project\":\"/w\",\"timestamp\":%d}\n", display, ms)
}

// #177: a profile's own projects merges into the shared store by copying, so a
// store on another filesystem — reached through a link, the shape of the
// incident machine — takes every file; the profile then links at the store and
// its paste cache shares the same way.
func TestSetupMergesProfileHistoryIntoTheSharedStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	store := filepath.Join(home, ".claude", "projects")
	if second := secondFS(t, home); second != "" {
		t.Logf("store on a second filesystem: %s", second)
		real := filepath.Join(second, "store")
		if err := os.MkdirAll(real, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, store); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(profiles, "p/projects/slug/s1.jsonl"), "session one\n")
	mustWrite(t, filepath.Join(profiles, "p/paste-cache/abc"), "pasted\n")
	mustWrite(t, filepath.Join(home, ".claude/projects/slug/native.jsonl"), "native\n")
	var errs []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("setup failed: %v", errs)
	}
	dir := filepath.Join(profiles, "p")
	link := filepath.Join(dir, "projects")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("profile history must link at the shared store: %v", err)
	}
	for p, want := range map[string]string{
		filepath.Join(link, "slug/s1.jsonl"):           "session one\n",
		filepath.Join(link, "slug/native.jsonl"):       "native\n",
		filepath.Join(store, "slug/s1.jsonl"):          "session one\n",
		filepath.Join(home, ".claude/paste-cache/abc"): "pasted\n",
	} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Errorf("%s = %q (%v), want %q", p, b, err, want)
		}
	}
	if fi, err := os.Lstat(filepath.Join(dir, "paste-cache")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the paste cache must link at the shared store: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "projects.*")); len(left) != 0 {
		t.Errorf("no backup may remain: %v", left)
	}
	if !ProfileOK(profiles, "p") {
		t.Error("a shared profile must pass the fast path")
	}
}

// #177: prompt history is shared without losing a record — the shared file
// keeps its own records and gains the profile's missing ones, appended in
// their timestamp order (an identical record collapses, a line no reader can
// order keeps its place at the end), and the profile links at the shared file.
func TestSetupSharesPromptHistoryWithoutLosingARecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	mustWrite(t, filepath.Join(home, ".claude/history.jsonl"), hrec(200, "b")+hrec(400, "d"))
	mustWrite(t, filepath.Join(profiles, "p/history.jsonl"), hrec(100, "a")+hrec(300, "c")+hrec(200, "b")+"not json\n")
	var errs []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("setup failed: %v", errs)
	}
	merged, err := os.ReadFile(filepath.Join(home, ".claude/history.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	want := hrec(200, "b") + hrec(400, "d") + hrec(100, "a") + hrec(300, "c") + "not json\n"
	if string(merged) != want {
		t.Errorf("shared history =\n%q\nwant\n%q", merged, want)
	}
	if fi, err := os.Lstat(filepath.Join(profiles, "p/history.jsonl")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("profile history must link at the shared file: %v", err)
	}
	if !ProfileOK(profiles, "p") {
		t.Error("a shared profile must pass the fast path")
	}
}

// #177: a profile with a live session is left unchanged at launch — no swap,
// no failure — and merges once the session has ended. Claude Code records each
// session as sessions/<pid>.json under the config dir it runs with.
func TestSetupLeavesABusyProfileOnItsOwnHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	projects := filepath.Join(profiles, "p/projects")
	mustWrite(t, filepath.Join(projects, "slug/s1.jsonl"), "session one\n")
	sess := exec.Command("/bin/sleep", "30")
	if err := sess.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { sess.Process.Kill(); sess.Wait() }()
	sessions := filepath.Join(profiles, "p/sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessions, strconv.Itoa(sess.Process.Pid)+".json"),
		[]byte(fmt.Sprintf("{\"pid\":%d,\"sessionId\":\"s\"}\n", sess.Process.Pid)), 0o644); err != nil {
		t.Fatal(err)
	}
	var notes, errs []string
	log, errf := func(s string) { notes = append(notes, s) }, func(m string) { errs = append(errs, m) }
	before := inodeOf(t, projects)
	if !SetupProfile(profiles, "p", "proxy", log, errf) {
		t.Fatalf("a busy profile must still launch: %v", errs)
	}
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("a busy profile's history must stay a real dir: %v", err)
	}
	if after := inodeOf(t, projects); after != before {
		t.Errorf("a busy profile's history dir must keep its inode: %d -> %d", before, after)
	}
	if b, _ := os.ReadFile(filepath.Join(projects, "slug/s1.jsonl")); string(b) != "session one\n" {
		t.Error("a busy profile's transcripts must be untouched")
	}
	if left, _ := filepath.Glob(filepath.Join(profiles, "p", "projects.*")); len(left) != 0 {
		t.Errorf("a busy profile must not grow backups: %v", left)
	}
	deferred := false
	for _, n := range notes {
		if strings.Contains(n, "live session") {
			deferred = true
		}
	}
	if !deferred {
		t.Errorf("the deferral must be reported: %v", notes)
	}
	// The session ends; the next launch merges.
	if err := sess.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = sess.Wait() // killed by the test; its exit status is not under test
	notes, errs = nil, nil
	if !SetupProfile(profiles, "p", "proxy", log, errf) {
		t.Fatalf("setup after the session ended failed: %v", errs)
	}
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("an idle profile's history must link at the store: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(projects, "slug/s1.jsonl")); err != nil || string(b) != "session one\n" {
		t.Errorf("the merged transcript must be readable through the link: %q %v", b, err)
	}
}

// #177: a profile whose projects links at the user's own store on another disk
// merges too; the disk keeps every file and only the profile's link is
// re-pointed at the shared store.
func TestSetupMigratesAProfileWhoseHistoryLinksToAnotherDisk(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	elsewhere := filepath.Join(home, "disk/p/projects")
	mustWrite(t, filepath.Join(elsewhere, "slug/s1.jsonl"), "own store\n")
	mustLink(t, elsewhere, filepath.Join(profiles, "p/projects"))
	var errs []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("setup failed: %v", errs)
	}
	if b, err := os.ReadFile(filepath.Join(elsewhere, "slug/s1.jsonl")); err != nil || string(b) != "own store\n" {
		t.Errorf("the other disk must be left intact: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude/projects/slug/s1.jsonl")); err != nil || string(b) != "own store\n" {
		t.Errorf("the shared store must hold the transcript: %q %v", b, err)
	}
	link := filepath.Join(profiles, "p/projects")
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the profile must link at the shared store: %v", err)
	}
	if resolved(link) != resolved(filepath.Join(home, ".claude/projects")) {
		t.Error("the profile's link must point at the shared store")
	}
	if !ProfileOK(profiles, "p") {
		t.Error("a migrated profile must pass the fast path")
	}
}

// #177: a store that refuses writes must not fail the launch — the profile
// keeps its own history, whole, and the deferral is reported.
func TestSetupKeepsTheProfileLaunchableWhenTheStoreRefuses(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	slug := filepath.Join(home, ".claude/projects/slug")
	mustWrite(t, filepath.Join(slug, "native.jsonl"), "native\n")
	mustWrite(t, filepath.Join(profiles, "p/projects/slug/s1.jsonl"), "session one\n")
	if err := os.Chmod(slug, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(slug, 0o755)
	var notes, errs []string
	if !SetupProfile(profiles, "p", "proxy", func(s string) { notes = append(notes, s) }, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("a refusing store must not fail the launch: %v", errs)
	}
	projects := filepath.Join(profiles, "p/projects")
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the profile must keep its own history: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(projects, "slug/s1.jsonl")); err != nil || string(b) != "session one\n" {
		t.Errorf("every transcript must survive: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(slug, "native.jsonl")); err != nil || string(b) != "native\n" {
		t.Errorf("the store must be untouched: %q %v", b, err)
	}
	deferred := false
	for _, n := range notes {
		if strings.Contains(n, "the merge into the shared store did not complete") {
			deferred = true
		}
	}
	if !deferred {
		t.Errorf("the failed merge must be reported: %v", notes)
	}
}

// #185: with ~/.claude/projects a link to an unmounted volume, MkdirAll on it
// failed and every launch exited `cannot create profile`. The launch now runs
// on the profile's own history and says why the store was not linked.
func TestSetupKeepsTheProfileOnItsOwnHistoryWhenTheStoreIsUnmounted(t *testing.T) {
	for _, throughStore := range []bool{false, true} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		profiles := filepath.Join(home, ".config/ccmorph/profiles")
		mustLink(t, filepath.Join(home, "gone/projects"), filepath.Join(home, ".claude/projects"))
		projects := filepath.Join(profiles, "p/projects")
		if throughStore {
			mustLink(t, filepath.Join(home, ".claude/projects"), projects)
		} else {
			mustWrite(t, filepath.Join(projects, "slug/s1.jsonl"), "session one\n")
		}
		var notes, errs []string
		if !SetupProfile(profiles, "p", "proxy",
			func(s string) { notes = append(notes, s) }, func(m string) { errs = append(errs, m) }) {
			t.Fatalf("throughStore=%v: a launch must not fail on an unmounted store: %v", throughStore, errs)
		}
		if len(errs) != 0 {
			t.Errorf("throughStore=%v: no refusal expected: %v", throughStore, errs)
		}
		if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("throughStore=%v: the profile must run on its own real history dir: %v %v", throughStore, fi, err)
		}
		if !throughStore {
			if b, err := os.ReadFile(filepath.Join(projects, "slug/s1.jsonl")); err != nil || string(b) != "session one\n" {
				t.Errorf("the profile's own transcript must survive: %q %v", b, err)
			}
		}
		said := false
		for _, n := range notes {
			if strings.Contains(n, "cannot be reached") {
				said = true
			}
		}
		if !said {
			t.Errorf("throughStore=%v: the unreachable store must be reported: %v", throughStore, notes)
		}
	}
}

// #185: a profile-local paste-cache that links at the user's own dir elsewhere
// is content to merge, like projects — not a refusal. The dir it points at is
// left intact and the profile ends up on the shared store.
func TestSetupMergesAPasteCacheThatLinksElsewhere(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	disk := filepath.Join(home, "disk/paste-cache")
	mustWrite(t, disk+"/a.txt", "pasted\n")
	mustLink(t, disk, filepath.Join(profiles, "p/paste-cache"))
	var errs []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("a paste-cache link elsewhere must not fail provisioning: %v", errs)
	}
	if fi, err := os.Lstat(filepath.Join(profiles, "p/paste-cache")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the profile must link at the shared paste cache: %v %v", fi, err)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude/paste-cache/a.txt")); err != nil || string(b) != "pasted\n" {
		t.Errorf("the pasted text must reach the shared store: %q %v", b, err)
	}
	if b, err := os.ReadFile(disk + "/a.txt"); err != nil || string(b) != "pasted\n" {
		t.Errorf("the user's own dir must keep every file: %q %v", b, err)
	}
}

// #185: a launch that holds the profile's live lock (its claude is running, or
// about to) must never have its shared dirs swapped under it, even though it
// has not written sessions/<pid>.json yet. The merge waits for the next idle
// launch. When that live launch ends, the next launch merges.
func TestSetupNeverSwapsUnderALaunchThatLostTheLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	projects := filepath.Join(profiles, "p/projects")
	mustWrite(t, projects+"/slug/s1.jsonl", "session one\n")
	before := inodeOf(t, projects)
	lockDir := filepath.Join(filepath.Dir(profiles), ".locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	other, err := os.OpenFile(filepath.Join(lockDir, "p.live"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	var notes, errs []string
	log, errf := func(s string) { notes = append(notes, s) }, func(m string) { errs = append(errs, m) }
	t.Cleanup(func() { ReleaseLive(profiles, "p") })
	if !SetupProfile(profiles, "p", "proxy", log, errf) {
		t.Fatalf("a launch sharing a live profile must still succeed: %v", errs)
	}
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the live launch's history must not be swapped: %v %v", fi, err)
	}
	if after := inodeOf(t, projects); after != before {
		t.Errorf("the live launch's history dir must keep its inode: %d -> %d", before, after)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "another launch") {
		t.Errorf("the wait must be reported: %v", notes)
	}
	// That launch ends; the next one merges.
	other.Close()
	// #205: Linux flock(2) removes the existing shared lock before it tries a
	// conversion, so the failed upgrade above must leave this launch holding its
	// shared lock, not none. A probe that can take the exclusive lock here means
	// the session would run through the unprotected window the lock covers.
	probe, err := os.OpenFile(filepath.Join(lockDir, "p.live"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		probe.Close()
		t.Fatal("a failed upgrade must leave the launch holding its live lock")
	}
	probe.Close()
	notes, errs = nil, nil
	if !SetupProfile(profiles, "p", "proxy", log, errf) {
		t.Fatalf("setup after the live launch ended failed: %v", errs)
	}
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("an idle profile's history must link at the store: %v %v", fi, err)
	}
}

// #185: a launch that loses the setup lock (another launch holds it) still
// marks itself live, so the winner — which sampled the pid list before this
// session registered — never merges under it.
func TestSetupMarksTheLaunchLiveEvenWhenTheSetupLockIsHeld(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	projects := filepath.Join(profiles, "p/projects")
	mustWrite(t, projects+"/slug/s1.jsonl", "session one\n")
	lockDir := filepath.Join(filepath.Dir(profiles), ".locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(filepath.Join(lockDir, "p.lock"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	var errs []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("a launch that lost the setup lock must still succeed: %v", errs)
	}
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the loser must not swap its own history either: %v %v", fi, err)
	}
	probe, err := os.OpenFile(filepath.Join(lockDir, "p.live"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("a launch that lost the setup lock must still hold the profile's live lock")
	}
}

// #185: on a home where claude only ever runs through ccmorph, the shared
// history file is never created by claude, ProfileOK skipped its check and
// said provisioned, so the second launch never shared the profile's prompt
// history. Setup creates the shared file it links at, and ProfileOK insists
// on the link.
func TestSetupSharesPromptHistoryOnAHomeClaudeNeverRanOn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	shared := filepath.Join(home, ".claude/history.jsonl")
	if _, err := os.Lstat(shared); !os.IsNotExist(err) {
		t.Fatalf("the fixture must start with no shared history: %v", err)
	}
	var errs []string
	errf := func(m string) { errs = append(errs, m) }
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, errf) {
		t.Fatalf("setup failed: %v", errs)
	}
	// claude appends its prompt history through the profile's link.
	f, err := os.OpenFile(filepath.Join(profiles, "p/history.jsonl"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(hrec(100, "first")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// The second launch: whatever the fast path says, the prompt history is shared.
	if !ProfileOK(profiles, "p") {
		if !SetupProfile(profiles, "p", "proxy", func(string) {}, errf) {
			t.Fatalf("second setup failed: %v", errs)
		}
	}
	if b, err := os.ReadFile(shared); err != nil || !strings.Contains(string(b), "first") {
		t.Fatalf("the second launch must share the prompt history: %q %v", b, err)
	}
	if !ProfileOK(profiles, "p") {
		t.Error("a profile sharing its prompt history must pass the fast path")
	}
}

// #185: a holder stuck on a stalled volume must not hang the launch. HoldLive
// gives up after its deadline and the launch proceeds on its own history.
func TestHoldLiveGivesUpOnAStuckHolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	projects := filepath.Join(profiles, "p/projects")
	mustWrite(t, projects+"/slug/s1.jsonl", "session one\n")
	lockDir := filepath.Join(filepath.Dir(profiles), ".locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(filepath.Join(lockDir, "p.live"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(paths.SetLockWait(0))
	// #217: the nil says the lock was not taken, and the error says why — a
	// stuck holder, not a lock file that could not be made.
	if f, why := HoldLive(profiles, "p", nil); f != nil || !errors.Is(why, paths.ErrLiveHeld) {
		t.Fatalf("a stuck holder must not be waited on past the deadline: %v", why)
	}
	var errs []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("the launch must proceed while the lock is stuck: %v", errs)
	}
	if fi, err := os.Lstat(projects); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("a stuck holder must not have its history swapped either: %v %v", fi, err)
	}
}

// #217: HoldLive's nil meant one thing to every caller — a holder — so a lock
// file that could not be made at all was reported as a stuck launch. The error
// tells the two apart.
func TestHoldLiveNamesALockFileItCannotMake(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	if err := os.MkdirAll(filepath.Dir(profiles), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(profiles), ".locks"), []byte("not a dir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, why := HoldLive(profiles, "p", nil)
	if f != nil {
		t.Fatal("a lock file that cannot be made must not be held")
	}
	if why == nil || errors.Is(why, paths.ErrLiveHeld) {
		t.Fatalf("an unmakeable lock file is not a stuck holder: %v", why)
	}
}

// GH-837: rm and add's rollback take a removed profile's live lock with it,
// but only when no launch holds it — unlinking a held lock lets the next launch
// make a second file beside the one still held, and the #185 cover is gone.
func TestRemoveLiveTakesAFreeLockAndKeepsAHeldOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := RemoveLive(profiles, "p"); err != nil {
		t.Fatalf("no lock file is nothing to remove: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(lock)); !os.IsNotExist(err) {
		t.Fatalf("removing a lock that is not there must not make .locks: %v", err)
	}
	// This process's own hold goes first, so the file it just made can go too.
	if f, why := HoldLive(profiles, "p", nil); f == nil {
		t.Fatalf("the lock must be taken: %v", why)
	}
	if err := RemoveLive(profiles, "p"); err != nil {
		t.Fatalf("a lock this process holds must be removable: %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("RemoveLive must remove the lock file: %v", err)
	}
	if f, why := HoldLive(profiles, "p", nil); f == nil {
		t.Fatalf("the lock must be made again after removal: %v", why)
	}
	ReleaseLive(profiles, "p")
	// Another process's hold is the profile's cover and stays.
	holder, err := os.OpenFile(lock, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLive(profiles, "p"); !errors.Is(err, paths.ErrLiveHeld) {
		t.Fatalf("a held lock must not be unlinked: %v", err)
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Fatalf("a held lock must still exist: %v", err)
	}
	holder.Close()
	if err := RemoveLive(profiles, "p"); err != nil {
		t.Fatalf("the freed lock must be removable: %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("the freed lock must be gone: %v", err)
	}
}

// GH-837 (merge gate): a launch opens the live lock and only then flocks it.
// An rm that unlinks in that window leaves the launch locking an inode the
// path no longer names, while the next HoldLive makes and locks a second file
// at the same path — two live locks for one profile. HoldLive now checks that
// the descriptor is still what the path names and starts the take again.
func TestHoldLiveRetakesTheLockWhenAnRmUnlinksItBeforeTheFlock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The unlink a concurrent rm performs lands between the open and the flock.
	liveAfterOpen = func() {
		liveAfterOpen = nil // one unlink, as one concurrent rm does
		os.Remove(lock)
	}
	t.Cleanup(func() { liveAfterOpen = nil })
	f, why := HoldLive(profiles, "p", nil)
	if f == nil {
		t.Fatalf("the take must start again after the unlink: %v", why)
	}
	defer ReleaseLive(profiles, "p")
	if !paths.LockNamesPath(f, lock) {
		t.Fatal("HoldLive must not return a lock on an inode the path no longer names")
	}
	// The lock the path names is the only one: a second take on the path is
	// refused while this process holds it.
	other, err := os.OpenFile(lock, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Fatal("two descriptors must not hold the live lock at one path")
	}
}

// GH-837 (merge gate): the same window seen from rm's side. A file that
// replaces the one RemoveLive opened is a lock someone else may hold, so rm
// must not unlink it; it reports the holder instead.
func TestRemoveLiveKeepsAReplacementLockItDidNotOpen(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var holder *os.File
	liveAfterOpen = func() {
		liveAfterOpen = nil // one replacement, as one concurrent rm would make
		os.Remove(lock)
		h, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(h.Fd()), syscall.LOCK_SH); err != nil {
			t.Fatal(err)
		}
		holder = h
	}
	t.Cleanup(func() {
		liveAfterOpen = nil
		if holder != nil {
			holder.Close()
		}
	})
	if err := RemoveLive(profiles, "p"); !errors.Is(err, paths.ErrLiveHeld) {
		t.Fatalf("a lock made at the path after the open must not be unlinked: %v", err)
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Fatalf("the replacement lock must survive: %v", err)
	}
}

// GH-837: a dangling link at the live lock path holds no lock. RemoveLive
// takes it away, or rm would offer it as a leftover on every run.
func TestRemoveLiveTakesADanglingLinkAway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "nowhere")
	if err := os.Symlink(target, lock); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLive(profiles, "p"); err != nil {
		t.Fatalf("a dangling link is removable: %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("the dangling link must go: %v", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("RemoveLive must not create the link's target: %v", err)
	}
}

// #1209: RemoveLiveWithCleanup deletes a leftover name's private state under
// the live lock's removal guard, so the callback must never run without
// proof that this removal owns the lock — and a lock it makes for a callback
// is retired with the callback's outcome, never left naming a name nobody
// holds. Each witness below fails if the callback is moved before the proof,
// after the unlink, or run over a held or replaced lock.
func TestRemoveLiveWithCleanupRunsTheCallbackOnlyUnderProof(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran := false
	cleanup := func() error { ran = true; return nil }
	// A held lock: the callback must not run, and the lock and its state stay.
	holder, err := os.OpenFile(lock, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLiveWithCleanup(profiles, "p", cleanup); !errors.Is(err, paths.ErrLiveHeld) {
		t.Fatalf("a held lock must refuse the cleanup: %v", err)
	}
	if ran {
		t.Fatal("the callback must not run while another process holds the live lock")
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Fatalf("a held lock must survive: %v", err)
	}
	holder.Close()
	// A replaced lock: a file made at the path after the open is someone
	// else's lock; the identity check refuses it and the callback stays shut.
	var replacement *os.File
	liveAfterOpen = func() {
		liveAfterOpen = nil // one replacement, as a concurrent taker would make
		os.Remove(lock)
		h, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(h.Fd()), syscall.LOCK_SH); err != nil {
			t.Fatal(err)
		}
		replacement = h
	}
	t.Cleanup(func() {
		liveAfterOpen = nil
		if replacement != nil {
			replacement.Close()
		}
	})
	ran = false
	if err := RemoveLiveWithCleanup(profiles, "p", cleanup); !errors.Is(err, paths.ErrLiveHeld) {
		t.Fatalf("a replacement lock must be read as a holder, not unlinked: %v", err)
	}
	if ran {
		t.Fatal("the callback must not run on a lock the path stopped naming")
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Fatalf("the replacement lock must survive: %v", err)
	}
	replacement.Close()
	// Proven holder: the callback runs under the exclusive hold, and the lock
	// goes with it.
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ran = false
	if err := RemoveLiveWithCleanup(profiles, "p", cleanup); err != nil {
		t.Fatalf("a free lock is removed with its cleanup: %v", err)
	}
	if !ran {
		t.Fatal("the callback must run once the lock is held exclusive and proved")
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("the lock goes with the cleanup")
	}
	// A failed callback keeps the lock (the state it was to delete stayed).
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("the leftover could not be removed")
	if err := RemoveLiveWithCleanup(profiles, "p", func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("the callback's failure is the removal's: %v", err)
	}
	if _, err := os.Lstat(lock); err != nil {
		t.Fatalf("a failed callback must keep the lock: %v", err)
	}
	os.Remove(lock)
	// No lock at all: one is made through the take protocol, held across the
	// callback, and retired after it.
	ran = false
	if err := RemoveLiveWithCleanup(profiles, "p", cleanup); err != nil {
		t.Fatalf("a cleanup with no lock may make its own: %v", err)
	}
	if !ran {
		t.Fatal("the callback must run under the made lock")
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("a lock made for the cleanup goes after it")
	}
	// A failed cleanup retires the temporary lock it was made under, too.
	if err := RemoveLiveWithCleanup(profiles, "p", func() error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("the failure still surfaces: %v", err)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("a temporary lock made for a failed cleanup must not survive it")
	}
	// A link at the path guards the callback (takers reject it) and only the
	// same link is unlinked after it — never its target.
	target := filepath.Join(home, "target")
	if err := os.WriteFile(target, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lock); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLiveWithCleanup(profiles, "p", func() error {
		if _, err := os.Lstat(lock); err != nil {
			return errors.New("the link must guard the path through the callback")
		}
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("a link is removable with a cleanup: %v", err)
	}
	if !ran {
		t.Fatal("the callback must run while the link guards the path")
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatal("only the link itself is unlinked after the callback")
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "private" {
		t.Fatalf("the link's target is never followed: %v %q", err, b)
	}
}

// The merge gate's rule for both regular-file paths: every unlink of a live
// lock happens while this removal's descriptor still holds it exclusive. The
// removal guard serializes only removers — ordinary takers do not pass
// through it — so an unlink made after the close could retire a lock another
// command has just taken. The seam is the window between the last proof and
// the unlink; a launch's own non-blocking take must fail inside it, on the
// existing lock and on the one made for the cleanup alike.
func TestRemoveLiveRetiresEveryLockWhileStillHoldingIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	sawHeld := 0
	liveBeforeRemove = func() {
		f, err := os.OpenFile(lock, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0)
		if err != nil {
			t.Errorf("the lock path could not be opened at the unlink window: %v", err)
			return
		}
		defer f.Close()
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			t.Errorf("the lock was open to a new taker before its unlink")
			syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			return
		}
		sawHeld++
	}
	t.Cleanup(func() { liveBeforeRemove = nil })
	// No lock at all: the one made for the cleanup must go while held.
	ran := false
	if err := RemoveLiveWithCleanup(profiles, "p", func() error { ran = true; return nil }); err != nil {
		t.Fatalf("a cleanup with no lock may make its own: %v", err)
	}
	if !ran {
		t.Fatal("the callback must run under the made lock")
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("the made lock must go after the cleanup: %v", err)
	}
	// An existing lock: the same proof guards its unlink.
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveLiveWithCleanup(profiles, "p", func() error { return nil }); err != nil {
		t.Fatalf("a free lock is removed with its cleanup: %v", err)
	}
	if sawHeld != 2 {
		t.Fatalf("both unlink windows must see the lock held, saw %d", sawHeld)
	}
	failure := errors.New("cleanup failed")
	if err := RemoveLiveWithCleanup(profiles, "p", func() error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("got %v, want callback error", err)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) || sawHeld != 3 {
		t.Fatalf("temporary lock must be retired while held even on failure: count %d, stat %v", sawHeld, err)
	}
}

func TestFailedCleanupLeavesAnExistingLockThatAppearedBeforeTheTemporaryOpen(t *testing.T) {
	profiles := filepath.Join(t.TempDir(), "profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	beforeTemporaryLiveOpen = func() {
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeTemporaryLiveOpen = nil })
	failure := errors.New("cleanup failed")
	if err := RemoveLiveWithCleanup(profiles, "p", func() error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("got %v, want callback error", err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("a failed callback must not retire the other caller's lock: %v", err)
	}
}

// GH-837 (merge gate): a link at the live lock path is never a live lock.
// HoldLive used to follow one with O_CREATE, make or open its target and lock
// it, while an rm that had already seen the link went on to unlink it: the
// launch then held a lock the path no longer named, and the next launch made
// and locked a second file there. HoldLive now refuses a link, so a launch
// that lands between rm seeing the link and unlinking it holds nothing the
// unlink could detach — whether the link dangles or names a real file.
func TestALinkAtTheLiveLockPathIsNeverALiveLock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		targetExists bool
	}{{"dangling", false}, {"naming a file", true}} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			profiles := filepath.Join(home, ".config/ccmorph/profiles")
			lock := paths.LiveLockPath(profiles, "p")
			if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(home, "target")
			if tc.targetExists {
				if err := os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, lock); err != nil {
				t.Fatal(err)
			}
			targetAsItWas := func(when string) {
				t.Helper()
				if _, err := os.Lstat(target); os.IsNotExist(err) == tc.targetExists {
					t.Fatalf("%s must leave the link's target as it was (exists=%v): %v", when, tc.targetExists, err)
				}
			}
			// The interleaving the gate forced: a launch runs after rm has
			// seen the link and before it unlinks it.
			var during *os.File
			var whyDuring error
			ran := false
			liveBeforeLinkRemove = func() {
				liveBeforeLinkRemove = nil
				ran = true
				during, whyDuring = HoldLive(profiles, "p", nil)
			}
			t.Cleanup(func() {
				liveBeforeLinkRemove = nil
				ReleaseLive(profiles, "p")
			})
			if err := RemoveLive(profiles, "p"); err != nil {
				t.Fatalf("a link at the lock path is removable: %v", err)
			}
			if !ran {
				t.Fatal("the launch must have run between rm seeing the link and unlinking it")
			}
			if during != nil || !errors.Is(whyDuring, paths.ErrLiveIsLink) {
				t.Fatalf("a launch must take no lock through a link at the lock path: held=%v why=%v", during != nil, whyDuring)
			}
			targetAsItWas("a refused launch and the removal")
			if _, err := os.Lstat(lock); !os.IsNotExist(err) {
				t.Fatalf("the link must go: %v", err)
			}
			// With the link gone, the next launch makes the one live lock at
			// the path and holds it; no second taker can lock it exclusively.
			f, why := HoldLive(profiles, "p", nil)
			if f == nil {
				t.Fatalf("a launch after the removal makes the lock: %v", why)
			}
			if fi, err := os.Lstat(lock); err != nil || !fi.Mode().IsRegular() || !paths.LockNamesPath(f, lock) {
				t.Fatalf("the launch must hold a regular file at the path: %v", err)
			}
			other, err := os.OpenFile(lock, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
				t.Fatal("a second taker locked the live lock exclusively while the launch holds it")
			}
		})
	}
}

// TestRemoveLiveHelperProcess is the rm of the GH-837 tests below, run as its
// own process the way `ccmorph rm` is. It does nothing unless one starts it.
func TestRemoveLiveHelperProcess(t *testing.T) {
	profiles := os.Getenv("GH837_REMOVE_LIVE_PROFILES")
	if profiles == "" {
		t.Skip("started only by the GH-837 tests that run an rm in its own process")
	}
	if ready := os.Getenv("GH837_REMOVE_LIVE_READY"); ready != "" {
		// Tells the test that started it this rm is about to call RemoveLive.
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveLive(profiles, "p"); err != nil {
		t.Fatalf("rm's RemoveLive: %v", err)
	}
}

// GH-837 (merge gate, 572edcd): two rm runs and a launch against a link at the
// live lock path. The first rm has seen the link and not yet unlinked it; a
// second rm in its own process clears the link; a launch then makes and holds
// a regular lock there; the first rm unlinks that lock, so the launch holds a
// file the path no longer names and the next launch can make a second one.
// Removals now take turns: the second rm waits for the first, the link is
// still there when the launch runs, and every lock a launch takes is the
// path's file.
func TestASecondRmWaitsForAFirstThatHasSeenALink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lock); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(home, "second-rm-ready")
	var second *exec.Cmd
	var secondOut strings.Builder
	var during *os.File
	var whyDuring error
	ran := false
	liveBeforeLinkRemove = func() {
		liveBeforeLinkRemove = nil
		ran = true
		second = exec.Command(os.Args[0], "-test.run=^TestRemoveLiveHelperProcess$", "-test.count=1")
		second.Env = append(os.Environ(), "GH837_REMOVE_LIVE_PROFILES="+profiles, "GH837_REMOVE_LIVE_READY="+ready)
		second.Stdout, second.Stderr = &secondOut, &secondOut
		if err := second.Start(); err != nil {
			t.Fatal(err)
		}
		// Wait for the second rm to reach RemoveLive, then give it a second
		// to clear the link if nothing makes it wait.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Lstat(ready); err == nil {
				break
			}
		}
		if _, err := os.Lstat(ready); err != nil {
			t.Fatalf("the second rm never reached RemoveLive: %v", err)
		}
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Lstat(lock); os.IsNotExist(err) {
				break
			}
		}
		during, whyDuring = HoldLive(profiles, "p", nil) // the launch
	}
	t.Cleanup(func() {
		liveBeforeLinkRemove = nil
		ReleaseLive(profiles, "p")
		if second != nil && second.ProcessState == nil {
			second.Process.Kill()
			second.Wait()
		}
	})
	if err := RemoveLive(profiles, "p"); err != nil {
		t.Fatalf("the first rm: %v", err)
	}
	if !ran {
		t.Fatal("the second rm and the launch must run between the first rm seeing the link and unlinking it")
	}
	if err := second.Wait(); err != nil {
		t.Fatalf("the second rm failed: %v\n%s", err, secondOut.String())
	}
	if during != nil && !paths.LockNamesPath(during, lock) {
		t.Fatal("the first rm unlinked the lock a launch made after the second rm cleared the link")
	}
	if during != nil || !errors.Is(whyDuring, paths.ErrLiveIsLink) {
		t.Fatalf("the second rm must wait for the first, so the launch still finds the link: held=%v why=%v", during != nil, whyDuring)
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("the link must be gone once both rm runs end: %v", err)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Fatalf("the link's target must be left as it was: %v", err)
	}
	f, why := HoldLive(profiles, "p", nil)
	if f == nil {
		t.Fatalf("a launch after both removals makes the lock: %v", why)
	}
	if fi, err := os.Lstat(lock); err != nil || !fi.Mode().IsRegular() || !paths.LockNamesPath(f, lock) {
		t.Fatalf("the launch must hold a regular file at the path: %v", err)
	}
	other, err := os.OpenFile(lock, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Fatal("a second taker locked the live lock exclusively while the launch holds it")
	}
}

// GH-837 (merge gate): the gate's sequence with a real launch and a real rm.
// The launch (HoldLive) has opened the live lock and not yet flocked it; an
// rm in another process removes the file in that window; the launch then
// flocks. The launch must end up holding the file the path names, and no
// second taker may lock that file exclusively while it does: one live lock,
// never an orphaned inode beside a second file at the path.
func TestALaunchHoldsThePathsLockWhenAnRmRemovesItMidTake(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	lock := paths.LiveLockPath(profiles, "p")
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	removed := false
	liveAfterOpen = func() {
		liveAfterOpen = nil // one rm, inside the first take's window
		rm := exec.Command(os.Args[0], "-test.run=^TestRemoveLiveHelperProcess$", "-test.count=1")
		rm.Env = append(os.Environ(), "GH837_REMOVE_LIVE_PROFILES="+profiles)
		if out, err := rm.CombinedOutput(); err != nil {
			t.Errorf("the rm process failed: %v\n%s", err, out)
		}
		_, err := os.Lstat(lock)
		removed = os.IsNotExist(err)
	}
	t.Cleanup(func() { liveAfterOpen = nil })
	f, why := HoldLive(profiles, "p", nil)
	if f == nil {
		t.Fatalf("the launch's take must succeed on the file the path names: %v", why)
	}
	defer ReleaseLive(profiles, "p")
	if !removed {
		t.Fatal("the rm must have removed the lock inside the launch's open-and-flock window")
	}
	if !paths.LockNamesPath(f, lock) {
		t.Fatal("the launch must hold the file the path names, not the inode the rm removed")
	}
	other, err := os.OpenFile(lock, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Fatal("a second taker locked the live lock exclusively while the launch holds it")
	}
}

// #185: the transcripts v0.5.0 and earlier merges parked beside a profile
// exist nowhere else and are merged into the shared store at the next idle
// launch, so their sessions return to /resume; a file the store already holds
// differently stays in its park and is reported.
func TestSetupMergesParkedTranscriptsIntoTheStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	park := filepath.Join(profiles, "p/projects.premigration.1.1")
	mustWrite(t, park+"/p/S2.jsonl", "park-free\n")
	// A colliding park: the store already holds a different file of this name.
	mustWrite(t, park+"/p/S.jsonl", "park-collide\n")
	mustWrite(t, filepath.Join(home, ".claude/projects/p/S.jsonl"), "shared\n")
	var notes, errs []string
	if !SetupProfile(profiles, "p", "proxy", func(s string) { notes = append(notes, s) }, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("setup failed: %v", errs)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude/projects/p/S2.jsonl")); err != nil || string(b) != "park-free\n" {
		t.Fatalf("a parked transcript must return to the shared store: %q %v", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".claude/projects/p/S.jsonl")); string(b) != "shared\n" {
		t.Fatalf("the store's own file must never be overwritten: %q", b)
	}
	if b, err := os.ReadFile(park + "/p/S.jsonl"); err != nil || string(b) != "park-collide\n" {
		t.Fatalf("a colliding park file must stay in its park: %q %v", b, err)
	}
	if _, err := os.Lstat(park + "/p/S2.jsonl"); !os.IsNotExist(err) {
		t.Errorf("a merged park file must leave the park: %v", err)
	}
	sawReport := false
	for _, n := range notes {
		if strings.Contains(n, "already holds a different copy") {
			sawReport = true
		}
	}
	if !sawReport {
		t.Errorf("the kept park file must be reported: %v", notes)
	}
}

// #185: the shared history is a link at the profile's own real history file —
// the reverse of the shape setup makes. Merging then deleted the link's target
// and left the store pointing at itself, so every later append failed ELOOP.
// The store path becomes the real file and the profile links at it.
// #205: the repair must never unlink the shared file before its replacement is
// there — a failed copy leaves both where they were, logged, never a failed
// launch — or every profile linking at the store is left with no history.
func TestSetupKeepsHistoryWhoseStoreLinksAtIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profiles := filepath.Join(home, ".config/ccmorph/profiles")
	own := filepath.Join(profiles, "p/history.jsonl")
	mustWrite(t, own, hrec(100, "kept"))
	shared := filepath.Join(home, ".claude/history.jsonl")
	mustLink(t, own, shared)
	// The copy into the store fails before anything is published.
	linkFile = func(a, b string) error { return &os.LinkError{Op: "link", Old: a, New: b, Err: syscall.EEXIST} }
	t.Cleanup(func() { linkFile = os.Link })
	var notes, errs []string
	if !SetupProfile(profiles, "p", "proxy", func(s string) { notes = append(notes, s) }, func(m string) { errs = append(errs, m) }) {
		t.Fatalf("a repair whose copy failed must not fail the launch: %v", errs)
	}
	if fi, err := os.Lstat(shared); err != nil {
		t.Fatalf("a failed repair must leave the shared history in place: %v", err)
	} else if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("a failed repair must not touch the shared path: %v", fi)
	}
	if fi, err := os.Lstat(own); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("a failed repair must leave the profile on its own copy: %v %v", fi, err)
	}
	if b, err := os.ReadFile(own); err != nil || !strings.Contains(string(b), "kept") {
		t.Fatalf("the records must survive a failed repair: %q %v", b, err)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "kept profile-local 'history.jsonl'") {
		t.Errorf("a failed repair must be logged: %v", notes)
	}
	for _, pat := range []string{home + "/.claude/history.jsonl.ccm-repair*", home + "/.claude/.ccm-copy-*"} {
		if left, _ := filepath.Glob(pat); len(left) != 0 {
			t.Errorf("a failed repair must leave no temp behind: %v", left)
		}
	}
	// The next launch, with the copy working, completes the repair.
	linkFile = os.Link
	var errs2 []string
	if !SetupProfile(profiles, "p", "proxy", func(string) {}, func(m string) { errs2 = append(errs2, m) }) {
		t.Fatalf("setup failed: %v", errs2)
	}
	if fi, err := os.Lstat(shared); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("the shared history must become a real file: %v %v", fi, err)
	}
	if b, err := os.ReadFile(shared); err != nil || !strings.Contains(string(b), "kept") {
		t.Fatalf("the records must survive: %q %v", b, err)
	}
	if fi, err := os.Lstat(own); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the profile must link at the shared file: %v %v", fi, err)
	}
	f, err := os.OpenFile(own, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("appending through the profile link must work: %v", err)
	}
	if _, err := f.WriteString(hrec(200, "later")); err != nil {
		t.Fatalf("appending through the profile link must work: %v", err)
	}
	f.Close()
	if b, _ := os.ReadFile(shared); !strings.Contains(string(b), "later") {
		t.Fatalf("an append through the profile link must reach the shared file: %q", b)
	}
	if !ProfileOK(profiles, "p") {
		t.Error("a profile sharing its prompt history must pass the fast path")
	}
}

func TestRemoveLiveWithCleanupLeavesAReplacementAtUnlink(t *testing.T) {
	for _, kind := range []string{"existing", "temporary", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			profiles := filepath.Join(t.TempDir(), "profiles")
			lock := paths.LiveLockPath(profiles, "p")
			if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "existing":
				if err := os.WriteFile(lock, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink("target", lock); err != nil {
					t.Fatal(err)
				}
			}
			err := RemoveLiveWithCleanup(profiles, "p", func() error {
				// Keep the old inode alive so the replacement cannot reuse it.
				if err := os.Rename(lock, lock+".old"); err != nil {
					t.Fatal(err)
				}
				return os.WriteFile(lock, []byte("replacement"), 0o600)
			})
			if !errors.Is(err, paths.ErrLiveReplaced) {
				t.Fatalf("want a replacement refusal, got %v", err)
			}
			if got, err := os.ReadFile(lock); err != nil || string(got) != "replacement" {
				t.Fatalf("replacement did not survive: %q, %v", got, err)
			}
		})
	}
}
