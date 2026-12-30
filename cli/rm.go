package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

// rmFlow owns profile locking, removal confirmation/cleanup, and atomic moves.
type rmFlow struct{ env *runtimeEnv }

// acquireLock holds every named profile's context lock in-process unless the
// caller already holds that exact key (CCMORPH_CONTEXT_LOCKED), exporting
// CCMORPH_PROFILE_LOCK_HELD so in-process writers and child commands do not
// deadlock. The returned release restores the environment and closes the locks.
func (r rmFlow) acquireLock(names ...string) (release func(), ok bool) {
	flow := r.env
	key := lockKey(names...)
	if os.Getenv("CCMORPH_CONTEXT_LOCKED") == key {
		return func() {}, true
	}
	restoreEnv := holdEnv([]string{"CCMORPH_STATE_DIR=" + flow.dir}, []string{"MODEL_WINDOW_PROFILE_CONF"})
	heldEnv, unlock, err := ctxwindow.AcquireProfileLocks(names)
	if err != nil {
		restoreEnv()
		flow.err(err.Error())
		return nil, false
	}
	restoreLock := holdEnv([]string{
		"CCMORPH_CONTEXT_LOCKED=" + key,
		"CCMORPH_PROFILE_LOCK_HELD=" + heldEnv,
	}, nil)
	return func() {
		restoreLock()
		restoreEnv()
		unlock()
	}, true
}

// rm is `ccmorph rm <profile>`: conf, private state, keychain item and lock.
func (flow *verbCLI) rm(args []string) int {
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
	if !profile.RemovableName(name) && !(profile.OwnStateName(name) && flow.env.profiles.hasConfName(name)) {
		return (profileGuard{env: flow.env}).rmBadName("rm", name)
	}
	// A name that differs only by case is refused before the leftover branch:
	// on a volume that ignores letter case, profiles/GW2 is the real gw2.
	if !flow.env.exists(name) && flow.env.profiles.caseTwin(name) != "" {
		flow.env.noProfile(name)
		return 1
	}
	r := rmFlow{env: flow.env}
	release, ok := r.acquireLock(name)
	if !ok {
		return 1
	}
	defer release()
	// What rm offers is what it will remove (GH-837): a leftover from a
	// cancelled sign-in is the profile home and the live lock, never the auth
	// directory the browser logins use, so the offer names only paths on disk.
	pdir, auth := filepath.Join(flow.env.profileDirs, name), filepath.Join(flow.env.dir, "auth", name)
	live := paths.LiveLockPath(flow.env.profileDirs, name)
	if !r.confirmTarget(name, pdir, auth, live) {
		return 1
	}
	if !flow.removeProfileDir(name) {
		flow.env.err("could not remove credential directory for '" + name + "'")
		return 1
	}
	_, rawConf, _ := ctxwindow.ReadConf(flow.env.conf(name))
	if err := os.Remove(flow.env.conf(name)); err != nil && !os.IsNotExist(err) {
		flow.env.err("could not remove profile '" + name + "'")
		return 1
	}
	delete(flow.env.profiles.cache.confReads, name) // what was removed must not be read back (GH-561)
	r.cleanupRemoved(name, live, rawConf)
	return r.finishRemoval(name)
}

func (r rmFlow) confirmTarget(name, pdir, auth, live string) bool {
	if !r.env.exists(name) {
		return r.confirmLeftovers(name, pdir, auth, live)
	}
	return r.confirmRemoval(name, pdir, auth)
}

func (r rmFlow) cleanupRemoved(name, live string, rawConf map[string]string) {
	l := r.env
	store.KeychainDelete(name, rawConf)
	os.Remove(paths.WriterLockPath(filepath.Dir(l.profileDirs), name))
	// A saved approval waits for a session that may never end now (#299).
	store.DropApprovals(l.profileDirs, name)
	// The live lock goes with the profile (GH-837), unless a launch still holds
	// it: that lock is its #185 cover, so it stays and rm says so.
	if err := store.RemoveLive(l.profileDirs, name); errors.Is(err, paths.ErrLiveHeld) {
		l.err("kept " + live + ": another launch of '" + name + "' still holds it — `lsof " + live + "` names the holder")
	} else if err != nil {
		l.err("kept " + live + ": " + err.Error())
	}
	daemonclient.EvictDaemonProfile(l.dir, name)
	for _, p := range append(bridge.BridgeFiles(filepath.Join(l.dir, "auth"), name), ops.AdapterFiles(filepath.Join(l.dir, "auth"), name)...) {
		os.Remove(p)
	}
}

func (r rmFlow) finishRemoval(name string) int {
	l := r.env
	// The clear reads the active file's own content, not l.profiles.active(): that read
	// refuses the legacy-length name a pre-#373 default can spell, and a refused
	// read is an active file left naming a profile that no longer exists (#551).
	active, _ := l.profiles.readActiveFile()
	active, _ = l.profiles.resolveActiveName(active)
	clearedDefault := active == name
	if clearedDefault {
		if err := os.Remove(filepath.Join(l.dir, "active")); err != nil && !os.IsNotExist(err) {
			l.err("could not clear default profile")
			return 1
		}
	}
	fmt.Println(l.colors.accent + "Removed" + l.colors.reset + " " + name)
	if len(l.profiles.confNames()) == 0 {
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

func (r rmFlow) confirmLeftovers(name string, candidates ...string) bool {
	l := r.env
	var leftover []string
	for _, p := range candidates {
		if paths.Lexists(p) {
			leftover = append(leftover, p)
		}
	}
	if len(leftover) == 0 {
		l.noProfile(name)
		return false
	}
	fmt.Fprintf(os.Stderr, "Profile '%s' has no .conf. Remove leftover private state?\n  %s\nShared conversation history will be kept.\n", name, strings.Join(leftover, "\n  "))
	if rc := ui.Confirm("Remove these leftovers?"); rc != 0 {
		// Esc at a terminal is already answered by the picker's own Cancelled
		// line (rc 2), and a second line would make rm the one command that
		// answers a leave twice. Answering No, or having no terminal to show
		// the prompt on, still needs this line to say nothing was removed.
		if rc != 2 || !isTTY(0) {
			l.err("cancelled; nothing removed")
		}
		return false
	}
	return true
}

func (r rmFlow) confirmRemoval(name, pdir, auth string) bool {
	l := r.env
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
	if rc := ui.Confirm("Remove this profile?"); rc != 0 {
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
		return false
	}
	return true
}

// removeProfileDir moves session history to native Claude Code before removing
// the profile directory.
func (flow *verbCLI) removeProfileDir(name string) bool {
	p := filepath.Join(flow.env.profileDirs, name)
	projects := filepath.Join(p, "projects")
	if fi, err := os.Lstat(projects); err == nil && fi.IsDir() && !paths.IsSymlink(p) {
		if !keepHistory(projects, filepath.Join(paths.ClaudeHome(), "projects")) {
			flow.env.err("kept '" + name + "': a session in its history collides with native history")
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
			flow.env.err("kept '" + name + "': could not look for its parked transcripts: " + err.Error())
			return false
		}
		parked = append(parked, hits...)
	}
	for _, d := range parked {
		if fi, err := os.Lstat(d); err == nil && fi.IsDir() {
			if !keepHistory(d, filepath.Join(paths.ClaudeHome(), "projects")) {
				flow.env.err("kept '" + name + "': a session in its history collides with native history")
				return false
			}
		}
	}
	if paths.Lexists(p) && os.RemoveAll(p) != nil {
		return false
	}
	if auth, ok := (&contextProjector{env: flow.env}).authDirQuiet(name); ok {
		if paths.IsDir(auth) {
			os.RemoveAll(auth)
		}
	} else {
		flow.env.err("auth directory for '" + name + "' is a symlink, refusing: " + filepath.Join(flow.env.dir, "auth", name))
	}
	return !paths.Lexists(p)
}

// mv is `ccmorph mv <old> <new>`, rolled back whole on any failure.
func (flow *verbCLI) mv(args []string) int {
	args = afterDashDash(args)
	if len(args) < 2 {
		flow.env.err("usage: " + usageLine("mv"))
		return 1
	}
	// A word the validator refuses can still name a conf on disk — the skipped
	// conf every listing prints a rename hint for — and a rename to a valid
	// name is the repair that makes it load again (GH-915). Only the old name
	// takes that path, and only one that has private state of its own: a new
	// name must always be one every reader can read back, so every other word
	// keeps the one refusal.
	for i, n := range args[:2] {
		if profile.ValidName(n) || (i == 0 && profile.OwnStateName(n) && flow.env.profiles.hasConfName(n)) {
			continue
		}
		return flow.env.badName("mv", n)
	}
	from, to := args[0], args[1]
	// A volume that ignores letter case cannot hold both names while the rename
	// runs, so a case-only rename is refused before any lock or write.
	if from != to && strings.EqualFold(from, to) {
		flow.env.err("'" + to + "' differs from '" + from + "' only by letter case; a rename cannot change only the case. Choose another name.")
		return 1
	}
	r := rmFlow{env: flow.env}
	release, locked := r.acquireLock(from, to)
	if !locked {
		return 1
	}
	defer release()
	if !flow.env.exists(from) {
		flow.env.noProfile(from)
		return 1
	}
	if flow.env.exists(to) {
		flow.env.err("'" + to + "' already exists")
		return 1
	}
	if twin := flow.env.profiles.caseTwin(to); twin != "" {
		flow.env.err(caseClashMsg(to, twin))
		return 1
	}
	if !r.moveState(from, to) {
		return 1
	}
	if store.KeychainRename(flow.env.dir, from, to) != nil {
		flow.env.err("renamed, but '" + to + "' still reads its credential from the keychain item of '" + from + "'")
	}
	// The rename moved the conf and the keychain move may have rewritten it:
	// a read of either name must see what mv left (GH-561).
	delete(flow.env.profiles.cache.confReads, from)
	delete(flow.env.profiles.cache.confReads, to)
	fmt.Println(flow.env.colors.accent + "Renamed" + flow.env.colors.reset + " " + flow.env.colors.bold + from + flow.env.colors.reset + " → " + flow.env.colors.bold + to + flow.env.colors.reset)
	return 0
}

type profileMove struct {
	from, to               string
	oldP, newP             string
	oldA, newA             string
	authRoot               string
	movedP, movedA, movedB bool
}

func (r rmFlow) moveState(from, to string) bool {
	l := r.env
	m := profileMove{
		from:     from,
		to:       to,
		oldP:     filepath.Join(l.profileDirs, from),
		newP:     filepath.Join(l.profileDirs, to),
		oldA:     filepath.Join(l.dir, "auth", from),
		newA:     filepath.Join(l.dir, "auth", to),
		authRoot: filepath.Join(l.dir, "auth"),
	}
	if paths.Lexists(m.newP) {
		l.err("profile directory '" + to + "' already exists — remove it first")
		return false
	}
	if paths.Lexists(m.oldP) {
		if os.Rename(m.oldP, m.newP) != nil {
			l.err("could not rename profile directory")
			return false
		}
		m.movedP = true
	}
	ok := os.Rename(l.conf(from), l.conf(to)) == nil
	if ok && paths.IsDir(m.oldA) {
		if paths.Lexists(m.newA) {
			l.err("auth directory for '" + to + "' already exists: " + m.newA + " — remove it first")
			ok = false
		} else if ok = os.Rename(m.oldA, m.newA) == nil; ok {
			m.movedA = true
		}
	}
	if ok {
		m.movedB = moveBridgeFiles(m.authRoot, from, to)
		ok = m.movedB
	}
	if ok && l.profiles.active() == from {
		ok = atomicWrite(filepath.Join(l.dir, "active"), to+"\n") == nil
	}
	if !ok {
		r.rollbackMove(m)
		l.err("could not rename profile")
		return false
	}
	return true
}

func (r rmFlow) rollbackMove(m profileMove) {
	l := r.env
	if paths.Lexists(l.conf(m.to)) {
		os.Rename(l.conf(m.to), l.conf(m.from))
	}
	if m.movedB {
		moveBridgeFiles(m.authRoot, m.to, m.from)
	}
	if m.movedA {
		os.Rename(m.newA, m.oldA)
	}
	if m.movedP {
		os.Rename(m.newP, m.oldP)
	}
}
