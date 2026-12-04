package cli

import (
	"errors"
	"fmt"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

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
	// The name mutex, taken by the inner rm before it reads any state or asks
	// anything: an add (or another rm, or a rename reaching the name) cannot
	// cut across this review, and this review's answer cannot go stale under
	// it (#1209). A name another command owns is refused here — before the
	// prompt, so no yes can be collected for a removal that will not run.
	nl, err := l.takeNameLock(name)
	if err != nil {
		if errors.Is(err, errNameBusy) {
			l.err(nameBusyMsg(name))
		} else {
			l.err(err.Error())
		}
		return 1
	}
	defer nl.release()
	pdir, auth := filepath.Join(l.profileDirs, name), filepath.Join(l.dir, "auth", name)
	live := paths.LiveLockPath(l.profileDirs, name)
	configured := l.exists(name)
	if !configured {
		var leftover []string
		for _, p := range []string{pdir, l.leftoverAuthPath(name), live} {
			if p != "" && paths.Lexists(p) {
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
	if configured {
		if !l.removeProfileDir(name) {
			l.err("could not remove credential directory for '" + name + "'")
			return 1
		}
	} else if err := l.removeLeftovers(name); err != nil {
		return 1
	}
	_, rawConf, _ := ctxwindow.ReadConf(l.conf(name))
	if err := os.Remove(l.conf(name)); err != nil && !os.IsNotExist(err) {
		l.err("could not remove profile '" + name + "'")
		return 1
	}
	delete(l.confReads, name) // what was removed must not be read back (GH-561)
	util.KeychainDelete(name, rawConf)
	if configured {
		// The context lock belongs to a configured profile's own coordination;
		// in the leftover branch it was never this removal's target — a lock
		// is coordination, not reviewed private state (#1209).
		os.Remove(filepath.Join(l.profileDirs, "..", ".locks", name+".lock"))
	}
	// A saved approval waits for a session that may never end now (#299).
	util.DropApprovals(l.profileDirs, name)
	// The live lock goes with the profile (GH-837), unless a launch still holds
	// it: that lock is its #185 cover, so it stays and rm says so. In the
	// leftover branch the lock was already retired with proof, inside
	// removeLeftovers.
	if configured {
		if err := util.RemoveLive(l.profileDirs, name); errors.Is(err, paths.ErrLiveHeld) {
			l.err("kept " + live + ": another launch of '" + name + "' still holds it — `lsof " + live + "` names the holder")
		} else if err != nil {
			l.err("kept " + live + ": " + err.Error())
		}
	}
	if configured || l.leftoverAuthPath(name) != "" {
		for _, p := range append(util.BridgeFiles(filepath.Join(l.dir, "auth"), name), util.AdapterFiles(filepath.Join(l.dir, "auth"), name)...) {
			os.Remove(p)
		}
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

// removeLeftovers is the leftover branch's removal (#1209): the reviewed
// private state goes only under proof that the name's live lock is this
// removal's — the inode held exclusive (made first when nothing is there, so
// a new taker cannot enter mid-delete), the callback and the unlink inside
// that hold — never while a launch of the name lives, and never by following
// a symlink: a symlinked leaf is unlinked as a link, its target staying put.
// A held, replaced or unavailable lock, or a callback that fails, keeps both
// lock and state and returns nonzero with the recovery named.
func (l *launcher) removeLeftovers(name string) error {
	live := paths.LiveLockPath(l.profileDirs, name)
	err := util.RemoveLiveWithCleanup(l.profileDirs, name, func() error {
		// Rescue history only from a real profile home. In particular, a
		// linked home must never send the history walk into its target.
		if p := filepath.Join(l.profileDirs, name); paths.IsSymlink(p) {
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return err
			}
		} else if !l.removeProfileHome(name) {
			return errors.New("the leftover private state could not be removed")
		}
		if auth := l.leftoverAuthPath(name); auth != "" {
			// RemoveAll handles directories, plain files and link leaves
			// without following the leaves. Any failure keeps rm nonzero.
			if err := os.RemoveAll(auth); err != nil {
				return fmt.Errorf("could not remove the private sign-in state for '%s': %w", name, err)
			}
		}
		if l.leftoverPrivateState(name) {
			// The blocker is what was reviewed, and success is measured
			// against it, not against the profile home alone: a piece of
			// private state still standing would go on refusing add
			// under a printed "Removed" (#1209).
			return errors.New("the leftover private state could not be removed")
		}
		return nil
	})
	switch {
	case err == nil:
	case errors.Is(err, paths.ErrLiveHeld):
		l.err("kept " + live + ": another launch of '" + name + "' still holds it — `lsof " + live + "` names the holder; nothing was removed")
	default:
		l.err("kept the leftover private state for '" + name + "': " + err.Error() + "; run ccmorph rm " + name + " to try again once the cause is cleared")
	}
	return err
}

// removeProfileDir is _ccm_remove_profile_dir: history moves to native first.
func (l *launcher) removeProfileDir(name string) bool {
	if !l.removeProfileHome(name) {
		return false
	}
	if auth, ok := l.authDirQuiet(name); ok {
		if fi, err := os.Stat(auth); err == nil && fi.IsDir() {
			os.RemoveAll(auth)
		}
	} else {
		l.err("auth directory for '" + name + "' is a symlink, refusing: " + filepath.Join(l.dir, "auth", name))
	}
	return !paths.Lexists(filepath.Join(l.profileDirs, name))
}

func (l *launcher) removeProfileHome(name string) bool {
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
	return true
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
	// Both names' mutexes, in canonical key order, before any state is read
	// or moved: a rename cannot walk into or out of a name an add is making
	// or an rm is reviewing, and two renames crossing the same pair cannot
	// hold one and wait for the other in opposite orders (#1209).
	held, err := l.takeNameLocks(from, to)
	if err != nil {
		if errors.Is(err, errNameBusy) {
			l.err("'" + from + "' cannot be renamed to '" + to + "' right now: one of the two names is being added, removed or renamed — try again in a moment")
		} else {
			l.err(err.Error())
		}
		return 1
	}
	defer func() {
		for _, nl := range held {
			nl.release()
		}
	}()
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
	movedP := false
	if paths.Lexists(oldP) {
		if os.Rename(oldP, newP) != nil {
			l.err("could not rename profile directory")
			return 1
		}
		movedP = true
	}
	ok := os.Rename(l.conf(from), l.conf(to)) == nil
	oldA, newA := filepath.Join(l.dir, "auth", from), filepath.Join(l.dir, "auth", to)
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
		if paths.Lexists(l.conf(to)) {
			os.Rename(l.conf(to), l.conf(from))
		}
		if movedB {
			moveBridgeFiles(authRoot, to, from)
		}
		if movedA {
			os.Rename(newA, oldA)
		}
		if movedP {
			os.Rename(newP, oldP)
		}
		l.err("could not rename profile")
		return 1
	}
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
