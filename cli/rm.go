package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
)

// locked re-runs this verb under the profile's context lock unless already
// inside it, as the zsh did through `model-window --locked`.
func (l *launcher) locked(key string, args []string) (int, bool) {
	if os.Getenv("CCMORPH_CONTEXT_LOCKED") == key {
		return 0, false
	}
	core := filepath.Join(l.libexec, "ccmorph-core")
	cmd := exec.Command(core, append([]string{"model-window", "--locked", key, core, "cli"}, args...)...)
	cmd.Env = append(append(os.Environ(), l.handoff()...), "CCMORPH_STATE_DIR="+l.dir, "CCMORPH_CONTEXT_LOCKED="+key)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return runRC(cmd), true
}

// lockKey is the `--locked` operand for these profiles: each name escaped so a
// comma inside a profile's own name stays part of it, then joined. A skipped
// conf's name may hold one, and the lock takes the name as it is spelled on
// disk, not as fragments of it (GH-915).
func lockKey(names ...string) string {
	esc := make([]string, len(names))
	for i, n := range names {
		esc[i] = strings.NewReplacer(`\`, `\\`, `,`, `\,`).Replace(n)
	}
	return strings.Join(esc, ",")
}

// afterDashDash is args with a leading separator removed — the form a name a
// shell would read as a flag is printed in (GH-915).
func afterDashDash(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
	}
	return args
}

// rm is `ccmorph rm <profile>`: conf, private state, keychain item and lock.
func (l *launcher) rm(args []string) int {
	raw := args
	args = afterDashDash(args)
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	// rm is the one verb that accepts the pre-#373 length: a profile made before
	// the limit can still be addressed and so must still be removable (#449).
	// Its refusal names its own, wider bound, not ValidName's (#551). And a
	// word that is exactly a conf on disk names the skipped profile every
	// listing prints a delete hint for: the hint runs here, whatever the name
	// rule makes of it (GH-915) — every other verb still answers it with the
	// one refusal. A stem with no private state of its own ("" from .conf, "."
	// from ..conf) is never one of them: rm must not reach the profiles
	// directory, and an empty operand stays the usage fault it always was.
	if !profile.RemovableName(name) && !(profile.OwnStateName(name) && l.hasConfName(name)) {
		return l.rmBadName("rm", name)
	}
	// A name that differs only by case is refused before the leftover branch:
	// on a volume that ignores letter case, profiles/GW2 is the real gw2.
	if !l.exists(name) && l.caseTwin(name) != "" {
		l.noProfile(name)
		return 1
	}
	// The re-exec keeps the separator a flag-shaped name came with: the inner
	// rm must read the same name, not a flag.
	if rc, done := l.locked(lockKey(name), append([]string{"rm"}, raw...)); done {
		return rc
	}
	// What rm offers is what it will remove (GH-837): a leftover from a
	// cancelled sign-in is the profile home and the live lock, never the auth
	// directory the browser logins use, so the offer names only paths on disk.
	pdir, auth := filepath.Join(l.profileDirs, name), filepath.Join(l.dir, "auth", name)
	live := paths.LiveLockPath(l.profileDirs, name)
	if !l.exists(name) {
		var leftover []string
		for _, p := range []string{pdir, auth, live} {
			if paths.Lexists(p) {
				leftover = append(leftover, p)
			}
		}
		if len(leftover) == 0 {
			l.noProfile(name)
			return 1
		}
		fmt.Fprintf(os.Stderr, "Profile '%s' has no .conf. Remove leftover private state?\n  %s\nShared conversation history will be kept.\n", name, strings.Join(leftover, "\n  "))
		if rc := uiConfirm("Remove these leftovers?"); rc != 0 {
			// Esc at a terminal is already answered by the picker's own Cancelled
			// line (rc 2), and a second line would make rm the one command that
			// answers a leave twice. Answering No, or having no terminal to show
			// the prompt on, still needs this line to say nothing was removed.
			if rc != 2 || !isTTY(0) {
				l.err("cancelled; nothing removed")
			}
			return 1
		}
	} else {
		// The removal the help page caps with "This cannot be undone" must ask
		// whoever runs rm, not only a terminal (#652): the same question the
		// leftover branch above asks, answered off a terminal by one line of
		// stdin exactly as every other [y/N] prompt is, defaulting to No like
		// the guide says (docs/guide.md). Deleting on an unanswered prompt is
		// not reachable (#724): a piped "n" is an answer of No, and a stdin
		// that closes without one names the ways through instead of removing.
		detail := "  " + l.conf(name)
		if paths.Lexists(pdir) {
			detail += "\n  " + pdir
		}
		if paths.Lexists(auth) {
			detail += "\n  " + auth
		}
		fmt.Fprintf(os.Stderr, "Remove profile '%s', its saved credential and private sign-in state?\n%s\nShared conversation history will be kept. This cannot be undone.\n", name, detail)
		if rc := uiConfirm("Remove this profile?"); rc != 0 {
			switch {
			case rc == 2 && !isTTY(0):
				// The stdin closed without an answer and no terminal was
				// there to show the prompt on: name both ways through (#724).
				l.err("no answer to confirm; nothing removed — confirm in a terminal, or pipe the answer: printf 'y' | ccmorph rm " + name)
			case rc != 2:
				// A leave (rc 2) is already answered by the picker's own
				// Cancelled line, as in the leftover branch; there is no
				// second way to reach here with rc 2 on a terminal.
				l.err("cancelled; nothing removed")
			}
			return 1
		}
	}
	if !l.removeProfileDir(name) {
		l.err("could not remove credential directory for '" + name + "'")
		return 1
	}
	_, rawConf, _ := ctxwindow.ReadConf(l.conf(name))
	if err := os.Remove(l.conf(name)); err != nil && !os.IsNotExist(err) {
		l.err("could not remove profile '" + name + "'")
		return 1
	}
	delete(l.confReads, name) // what was removed must not be read back (GH-561)
	util.KeychainDelete(name, rawConf)
	os.Remove(filepath.Join(l.profileDirs, "..", ".locks", name+".lock"))
	// A saved approval waits for a session that may never end now (#299).
	util.DropApprovals(l.profileDirs, name)
	// The live lock goes with the profile (GH-837), unless a launch still holds
	// it: that lock is its #185 cover, so it stays and rm says so.
	if err := util.RemoveLive(l.profileDirs, name); errors.Is(err, paths.ErrLiveHeld) {
		l.err("kept " + live + ": another launch of '" + name + "' still holds it — `lsof " + live + "` names the holder")
	} else if err != nil {
		l.err("kept " + live + ": " + err.Error())
	}
	for _, p := range append(util.BridgeFiles(filepath.Join(l.dir, "auth"), name), util.AdapterFiles(filepath.Join(l.dir, "auth"), name)...) {
		os.Remove(p)
	}
	// The clear reads the active file's own content, not l.active(): that read
	// refuses the legacy-length name a pre-#373 default can spell, and a refused
	// read is an active file left naming a profile that no longer exists (#551).
	active, _ := l.readActiveFile()
	clearedDefault := active == name
	if clearedDefault {
		if err := os.Remove(filepath.Join(l.dir, "active")); err != nil && !os.IsNotExist(err) {
			l.err("could not clear default profile")
			return 1
		}
	}
	fmt.Println(l.accent + "Removed" + l.reset + " " + name)
	if len(l.confNames()) == 0 {
		// Nothing is left to be the default, so "set one: ccmorph use" would
		// name a command with no profile to name — and the listing's own "No
		// profiles yet" would answer it one line later. A home with no conf is
		// repairable one way, and the removal summary names that way alone
		// (GH-971). A skipped conf still marks a home that is not empty.
		fmt.Println(noProfilesMsg)
	} else if clearedDefault {
		// The default left with the profile; the removal summary is where that
		// belongs, not two steps downstream at the next failed run (#652).
		l.err("default profile removed — set one: ccmorph use <profile>")
	}
	return 0
}

// removeProfileDir is _ccm_remove_profile_dir: history moves to native first.
func (l *launcher) removeProfileDir(name string) bool {
	p := filepath.Join(l.profileDirs, name)
	projects := filepath.Join(p, "projects")
	if fi, err := os.Lstat(projects); err == nil && fi.IsDir() && !paths.IsSymlink(p) {
		if !keepHistory(projects, filepath.Join(paths.ClaudeHome(), "projects")) {
			l.err("kept '" + name + "': a session in its history collides with native history")
			return false
		}
	}
	// Transcripts parked beside projects — the divergent duplicates the shared
	// merge kept (#177) and v0.5.0's backups share the premigration name — exist nowhere
	// else; they move to native history like any other, and a collision keeps
	// the profile the same way.
	parked := []string{}
	for _, pat := range []string{"projects.premigration.*"} {
		// #185: a state or home path holding a glob metacharacter made the
		// pattern malformed; the dropped error skipped the rescue and the
		// RemoveAll below deleted the parked transcripts.
		hits, err := filepath.Glob(filepath.Join(paths.GlobQuote(p), pat))
		if err != nil {
			l.err("kept '" + name + "': could not look for its parked transcripts: " + err.Error())
			return false
		}
		parked = append(parked, hits...)
	}
	for _, d := range parked {
		if fi, err := os.Lstat(d); err == nil && fi.IsDir() {
			if !keepHistory(d, filepath.Join(paths.ClaudeHome(), "projects")) {
				l.err("kept '" + name + "': a session in its history collides with native history")
				return false
			}
		}
	}
	if paths.Lexists(p) && os.RemoveAll(p) != nil {
		return false
	}
	if auth, ok := l.authDirQuiet(name); ok {
		if fi, err := os.Stat(auth); err == nil && fi.IsDir() {
			os.RemoveAll(auth)
		}
	} else {
		l.err("auth directory for '" + name + "' is a symlink, refusing: " + filepath.Join(l.dir, "auth", name))
	}
	return !paths.Lexists(p)
}

// keepHistory is _ccm_keep_history: regular files move into native history; a
// native link to the same file (or a dangling one) gives way, and a linked
// parent dir becomes a real one first (#466). False while any file stayed.
func keepHistory(from, to string) bool {
	var dirs, files []string
	filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == from {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else if d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	gives := func(dest, f string) bool {
		return paths.IsSymlink(dest) && (paths.SameFile(dest, f) || !paths.Exists(dest))
	}
	for _, f := range dirs {
		dest := filepath.Join(to, strings.TrimPrefix(f, from+"/"))
		if gives(dest, f) && os.Remove(dest) == nil {
			os.MkdirAll(dest, 0o755)
		}
	}
	for _, f := range files {
		dest := filepath.Join(to, strings.TrimPrefix(f, from+"/"))
		if gives(dest, f) {
			os.Remove(dest)
		}
		if paths.Lexists(dest) {
			continue
		}
		if os.MkdirAll(filepath.Dir(dest), 0o755) == nil {
			if os.Rename(f, dest) != nil {
				exec.Command("mv", f, dest).Run() // across volumes
			}
		}
	}
	left := false
	filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			left = true
			return fs.SkipAll
		}
		return nil
	})
	return !left
}

// moveBridgeFiles moves a profile's bridge state with the auth directory; a
// leftover under the new name is removed rather than joined. False, with every
// move undone, when a rename fails.
func moveBridgeFiles(root, from, to string) bool {
	src, dst := util.BridgeFiles(root, from), util.BridgeFiles(root, to)
	for i := range src {
		if !paths.Lexists(src[i]) {
			os.Remove(dst[i])
			continue
		}
		if os.Rename(src[i], dst[i]) != nil {
			for j := 0; j < i; j++ {
				if paths.Lexists(dst[j]) {
					os.Rename(dst[j], src[j])
				}
			}
			return false
		}
	}
	// A shared adapter's key names the profile it was made for, so none carries
	// over: its files go, and an adapter still running on them sees them gone and
	// ends.
	for _, name := range []string{from, to} {
		for _, f := range util.AdapterFiles(root, name) {
			os.Remove(f)
		}
	}
	return true
}

// mvHolds is what mv takes before the first write and keeps until the last
// one lands: the two profiles' live locks, and the sign-in move's commit or
// undo. Every exit from mv closes the locks and settles the keychain one way
// or the other (GH-1194).
type mvHolds struct {
	locks  []*os.File
	commit func()
	undo   func() error
}

func (h *mvHolds) closeLocks() {
	if h == nil {
		return
	}
	for _, f := range h.locks {
		f.Close() // never an unlink: the lock file is another launch's cover
	}
}

// finish settles the move: the sign-in change stays, the locks go.
func (h *mvHolds) finish() {
	if h == nil {
		return
	}
	if h.commit != nil {
		h.commit()
	}
	h.closeLocks()
}

// rollback reverses the sign-in move and closes the locks, answering the
// failure to restore the keychain, if there was one.
func (h *mvHolds) rollback() error {
	if h == nil {
		return nil
	}
	defer h.closeLocks()
	if h.undo == nil {
		return nil
	}
	return h.undo()
}

// nativeSigninMove is mv's macOS sign-in move, in the shape its seam holds.
func nativeSigninMove(oldDir, newDir string) (func(), func() error, error) {
	m, err := util.SigninMove(oldDir, newDir)
	if m == nil {
		return nil, nil, err
	}
	return m.Commit, m.Undo, err
}

// mvSigninHolds takes both profiles' live locks and moves the sign-in item
// before mv touches the filesystem, so a keychain refusal leaves every file
// as it was and a session running either profile cannot watch its sign-in
// move out from under it. The locks go in sorted order, so two crossing mv
// invocations cannot hold-and-wait on each other; LockWait bounds the wait
// (#185), and a held or unusable lock is a refusal.
func (l *launcher) mvSigninHolds(from, to string) (*mvHolds, error) {
	mover := l.signinMove
	if mover == nil {
		mover = nativeSigninMove
	}
	type lock struct {
		path, owner string
	}
	reqs := []lock{{paths.LiveLockPath(l.profileDirs, from), from}, {paths.LiveLockPath(l.profileDirs, to), to}}
	sort.Slice(reqs, func(i, j int) bool { return reqs[i].path < reqs[j].path })
	h := &mvHolds{}
	for _, r := range reqs {
		f, err := paths.TakeLive(r.path, syscall.LOCK_EX, nil, nil)
		if err != nil {
			h.closeLocks()
			if errors.Is(err, paths.ErrLiveHeld) {
				return nil, fmt.Errorf("another launch of '%s' still holds its live lock: %s", r.owner, r.path)
			}
			return nil, fmt.Errorf("could not take the live lock of '%s': %v", r.owner, err)
		}
		h.locks = append(h.locks, f)
	}
	commit, undo, err := mover(profile.ConfigDir(l.profileDirs, from), profile.ConfigDir(l.profileDirs, to))
	if err != nil {
		h.closeLocks()
		return nil, err
	}
	h.commit, h.undo = commit, undo
	return h, nil
}

// mv is `ccmorph mv <old> <new>`, rolled back whole on any failure.
func (l *launcher) mv(args []string) int {
	raw := args
	args = afterDashDash(args)
	if len(args) < 2 {
		l.err("usage: " + usageLine("mv"))
		return 1
	}
	// A word the validator refuses can still name a conf on disk — the skipped
	// conf every listing prints a rename hint for — and a rename to a valid
	// name is the repair that makes it load again (GH-915). Only the old name
	// takes that path, and only one that has private state of its own: a new
	// name must always be one every reader can read back, so every other word
	// keeps the one refusal.
	for i, n := range args[:2] {
		if profile.ValidName(n) || (i == 0 && profile.OwnStateName(n) && l.hasConfName(n)) {
			continue
		}
		return l.badName("mv", n)
	}
	from, to := args[0], args[1]
	// A volume that ignores letter case cannot hold both names while the rename
	// runs, so a case-only rename is refused before any lock or write.
	if from != to && strings.EqualFold(from, to) {
		l.err("'" + to + "' differs from '" + from + "' only by letter case; a rename cannot change only the case. Choose another name.")
		return 1
	}
	if rc, done := l.locked(lockKey(from, to), append([]string{"mv"}, raw...)); done {
		return rc
	}
	if !l.exists(from) {
		l.noProfile(from)
		return 1
	}
	if l.exists(to) {
		l.err("'" + to + "' already exists")
		return 1
	}
	if twin := l.caseTwin(to); twin != "" {
		l.err(caseClashMsg(to, twin))
		return 1
	}
	oldP, newP := filepath.Join(l.profileDirs, from), filepath.Join(l.profileDirs, to)
	if paths.Lexists(newP) {
		l.err("profile directory '" + to + "' already exists — remove it first")
		return 1
	}
	// An occupied auth directory is refused before anything moves (GH-1194):
	// the rename that rolled back after reaching for it was a refusal that
	// had already rearranged the state directory once.
	oldA, newA := filepath.Join(l.dir, "auth", from), filepath.Join(l.dir, "auth", to)
	if fi, err := os.Stat(oldA); err == nil && fi.IsDir() && paths.Lexists(newA) {
		l.err("auth directory for '" + to + "' already exists: " + newA + " — remove it first")
		return 1
	}
	// The sign-in move and both live locks come next, before the first
	// filesystem rename: a keychain refusal or a held lock then leaves every
	// file as it was, and the undo is held until every disk move (the active
	// file included) has landed (GH-1194).
	var holds *mvHolds
	if l.signinMove != nil || runtime.GOOS == "darwin" {
		var err error
		if holds, err = l.mvSigninHolds(from, to); err != nil {
			l.err("kept '" + from + "' where it is: " + err.Error())
			return 1
		}
	}
	movedP := false
	if paths.Lexists(oldP) {
		if err := os.Rename(oldP, newP); err != nil {
			if rb := holds.rollback(); rb != nil {
				l.err("could not rename profile directory; could not restore the sign-in item: " + rb.Error())
			} else {
				l.err("could not rename profile directory")
			}
			return 1
		}
		movedP = true
	}
	ok := os.Rename(l.conf(from), l.conf(to)) == nil
	movedA := false
	if fi, err := os.Stat(oldA); ok && err == nil && fi.IsDir() {
		if paths.Lexists(newA) {
			l.err("auth directory for '" + to + "' already exists: " + newA + " — remove it first")
			ok = false
		} else if ok = os.Rename(oldA, newA) == nil; ok {
			movedA = true
		}
	}
	authRoot := filepath.Join(l.dir, "auth")
	movedB := false
	if ok {
		if ok = moveBridgeFiles(authRoot, from, to); ok {
			movedB = true
		}
	}
	if ok && l.active() == from {
		ok = atomicWrite(filepath.Join(l.dir, "active"), to+"\n") == nil
	}
	if !ok {
		var stuck []string
		if paths.Lexists(l.conf(to)) {
			if err := os.Rename(l.conf(to), l.conf(from)); err != nil {
				stuck = append(stuck, "the profile conf")
			}
		}
		if movedB {
			if !moveBridgeFiles(authRoot, to, from) {
				stuck = append(stuck, "the bridge files")
			}
		}
		if movedA {
			if err := os.Rename(newA, oldA); err != nil {
				stuck = append(stuck, "the auth directory")
			}
		}
		if movedP {
			if err := os.Rename(newP, oldP); err != nil {
				stuck = append(stuck, "the profile directory")
			}
		}
		if err := holds.rollback(); err != nil {
			stuck = append(stuck, "the sign-in item ("+err.Error()+")")
		}
		if len(stuck) > 0 {
			l.err("could not rename profile; could not restore " + strings.Join(stuck, ", "))
		} else {
			l.err("could not rename profile")
		}
		return 1
	}
	holds.finish()
	if util.KeychainRename(l.dir, from, to) != nil {
		l.err("renamed, but '" + to + "' still reads its credential from the keychain item of '" + from + "'")
	}
	// The rename moved the conf and the keychain move may have rewritten it:
	// a read of either name must see what mv left (GH-561).
	delete(l.confReads, from)
	delete(l.confReads, to)
	fmt.Println(l.accent + "Renamed" + l.reset + " " + l.bold + from + l.reset + " → " + l.bold + to + l.reset)
	return 0
}
