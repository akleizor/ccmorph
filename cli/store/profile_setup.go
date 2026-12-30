package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/paths"
)

// ProfileOK reports whether the profile is fully provisioned (auth files, its
// history shared, the shared layer linked), so a launch needs no lock and no write.
func ProfileOK(profiles, name string) bool {
	if !profile.ValidName(name) {
		return false
	}
	dir := filepath.Join(profiles, name)
	canonical := paths.ClaudeHome()
	if !paths.IsDir(dir) || paths.IsSymlink(dir) || !paths.IsFile(dir+"/config.json") || !paths.IsFile(dir+"/.claude.json") {
		return false
	}
	for _, item := range sharedDirs {
		link, src := dir+"/"+item, canonical+"/"+item
		if !paths.IsDir(src) || !linkResolvesTo(link, src) {
			return false
		}
	}
	if !sharedFileLinksOK(dir, canonical) {
		return false
	}
	// Prompt history shares like the dirs, but a real profile-local file is
	// content to merge, not a deliberate override, so only a link at the
	// shared file passes (#177, #185: a missing shared file is not provisioned
	// either — setup creates it, and skipping the check left the history
	// per-profile forever on a home claude only ever runs through ccmorph).
	if h := canonical + "/history.jsonl"; !paths.IsFile(h) || !linkResolvesTo(dir+"/history.jsonl", h) {
		return false
	}
	return true
}

func sharedFileLinksOK(dir, canonical string) bool {
	for _, item := range sharedFiles {
		link, src := dir+"/"+item, canonical+"/"+item
		if !paths.Exists(src) {
			continue
		}
		if t, err := os.Readlink(link); err == nil {
			if (!filepath.IsAbs(t) || filepath.Clean(t) != filepath.Clean(src)) && resolved(link) != resolved(src) {
				return false
			}
		} else if !paths.Lexists(link) {
			return false
		}
	}
	return true
}

// SetupProfile provisions a profile idempotently. Notes go to log, refusals to
// errf (a refusal can follow the line that explains it); false when it failed.
// The shared-store phase runs under the profile's setup lock with the busy
// check inside it (#177): a live session's dirs are never swapped under it, and
// a merge that cannot be completed leaves the profile on its own copy —
// logged, never a failed launch.
func SetupProfile(profiles, name, kind string, log, errf func(string)) bool {
	return setupProfile(profiles, name, kind, false, log, errf)
}

// SetupProfileWithoutLive is SetupProfile for a verb that goes on when the
// profile's live lock cannot be made (`add`, `use`; #217). Every refusal is
// SetupProfile's; only an auth-file write that needed that lock is skipped and
// logged. No session starts without the lock, and the launch that can make it
// provisions the files first (ProvisionOK, GH-938).
func SetupProfileWithoutLive(profiles, name, kind string, log, errf func(string)) bool {
	return setupProfile(profiles, name, kind, true, log, errf)
}

// setupProfile is SetupProfile; withoutLive marks SetupProfileWithoutLive.
func setupProfile(profiles, name, kind string, withoutLive bool, log, errf func(string)) bool {
	fail := func(msg string) bool { errf(msg); return false }
	if !profile.ValidName(name) {
		return false
	}
	dir := filepath.Join(profiles, name)
	canonical := paths.ClaudeHome()
	if paths.IsSymlink(dir) || paths.IsSymlink(canonical) {
		return fail("refusing symlinked profile state for '" + name + "'")
	}
	unlock, serialized, lockErr := setupSerialize(profiles, name)
	defer unlock()
	if lockErr != nil {
		if !withoutLive {
			return fail(lockErr.Error())
		}
		log(lockErr.Error())
	}
	live, liveErr := HoldLive(profiles, name, log)
	releaseExclusive := setupUpgradeLive(profiles, name, live, serialized, log)
	if releaseExclusive != nil {
		defer releaseExclusive()
	}
	busy := setupHistoryBusy(dir, name, serialized, lockErr, releaseExclusive != nil, liveErr, log)
	unreachable, ok := setupSharedDirs(dir, canonical, name, log, fail)
	if !ok || !setupProvisionProfile(dir, name, kind, withoutLive, log, fail) {
		return false
	}
	for _, item := range append(append([]string{}, sharedDirs...), sharedFiles...) {
		if !setupSharedItem(canonical+"/"+item, dir+"/"+item, item, name, unreachable[item], busy, log, errf, fail) {
			return false
		}
	}
	if !busy && !setupIdleHistory(dir, canonical, name, unreachable["projects"], log, errf, fail) {
		return false
	}

	generated := filepath.Join(dir, settingscompose.GeneratedFile)
	if paths.IsSymlink(generated) {
		if os.Remove(generated) != nil {
			return fail("could not remove legacy settings link for '" + name + "'")
		}
	}
	return true
}

func setupIdleHistory(dir, canonical, name string, projectsUnreachable bool, log, errf func(string), fail func(string) bool) bool {
	// #185: recover transcripts parked by older launches or failed merges.
	if !projectsUnreachable {
		mergeParks(dir, canonical+"/projects", log)
	}
	return setupPromptHistory(canonical+"/history.jsonl", dir+"/history.jsonl", name, log, errf, fail)
}

func setupUpgradeLive(profiles, name string, live *os.File, serialized bool, log func(string)) func() {
	// #185: the merge runs only while this launch is the sole holder of the
	// profile's live lock. Another launch may have registered after the pid
	// sample below, or not yet at all; the lock covers its whole session.
	if !serialized || live == nil {
		return nil
	}
	lock := paths.LiveLockPath(profiles, name)
	if paths.FlockFile(int(live.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		liveMu.Lock()
		liveEx[lock]++
		liveMu.Unlock()
		// The exclusive hold covers the whole setup, history merge included.
		// A whole-file writer's nested hold counts itself in liveEx and
		// leaves the descriptor exclusive; only the outermost release goes
		// back to the shared lock a live session holds (#938).
		return func() {
			liveMu.Lock()
			liveEx[lock]--
			rem := liveEx[lock]
			if rem <= 0 {
				delete(liveEx, lock)
			}
			cur, still := liveFDs[lock]
			if rem <= 0 && still && cur == live {
				paths.FlockWithin(live, syscall.LOCK_SH) // back to live, for claude
			}
			liveMu.Unlock()
		}
	}
	if !paths.FlockWithin(live, syscall.LOCK_SH) {
		// #205: Linux flock(2) drops the existing shared lock before it tries
		// a conversion, so a failed upgrade leaves this launch holding
		// nothing; take the shared lock back. Only a stuck exclusive holder
		// in that window defeats it, and then the launch cannot be covered.
		log("lost the live lock for '" + name + "' after a failed upgrade; shared history left unchanged")
		ReleaseLive(profiles, name)
	}
	return nil
}

func setupHistoryBusy(dir, name string, serialized bool, lockErr error, exclusive bool, liveErr error, log func(string)) bool {
	pids := liveSessions(dir)
	// A live session's sandbox watches the dirs its config tree resolves
	// through, and its transcript appends reopen by pathname: swapping
	// projects/ or history.jsonl under it quarantines or loses writes. Busy
	// means the launch goes ahead on the profile's own history, unchanged —
	// never a failure, never a half-migrated dir (#177).
	busy := !serialized || !exclusive || len(pids) > 0
	if serialized && !exclusive {
		if liveErr != nil && !errors.Is(liveErr, paths.ErrLiveHeld) {
			log("shared history for '" + name + "' left unchanged: " + liveErr.Error())
		} else {
			log("another launch of '" + name + "' is live or starting; shared history left unchanged")
		}
	}
	if len(pids) > 0 {
		log("profile '" + name + "' has live session(s) " + strings.Join(pidsText(pids), ",") + "; shared history left unchanged")
	}
	if !serialized && lockErr == nil {
		log("setup lock for '" + name + "' is held elsewhere; shared history left unchanged")
	}
	return busy
}

func setupSharedDirs(dir, canonical, name string, log func(string), fail func(string) bool) (map[string]bool, bool) {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return nil, fail("cannot create profile '" + name + "' at '" + dir + "': " + err.Error())
	}
	// #185: a shared history store may sit on a volume that is not mounted —
	// ~/.claude/projects as a link to another disk. Its absence is logged and
	// the profile keeps its own history; only the rest of the shared layer is
	// required to provision.
	unreachable := map[string]bool{}
	for _, d := range sharedDirs {
		src := canonical + "/" + d
		if err := os.MkdirAll(src, 0o777); err != nil {
			if !historyShares[d] {
				return nil, fail("cannot prepare shared '" + d + "' at '" + src + "' for '" + name + "': " + err.Error())
			}
			unreachable[d] = true
			log("shared '" + d + "' at '" + src + "' cannot be reached; profile '" + name + "' stays on its own '" + d + "'")
		}
	}
	return unreachable, true
}

func setupProvisionProfile(dir, name, kind string, withoutLive bool, log func(string), fail func(string) bool) bool {
	// Best effort: mkdir already set the mode, and a filesystem refusing chmod must
	// not brick provisioning. Only the profile's own dir: ~/.claude is Claude Code's,
	// and its mode is the user's to set.
	_ = os.Chmod(dir, 0o700)
	if err := provisionProfile(dir, kind); err != nil {
		switch {
		case errors.Is(err, ErrProfileInUse):
			// A session or another launch holds the profile's live lock, so the
			// auth files are not rewritten under it: they stay as they are and
			// the next launch provisions them (ProvisionOK). Nothing records
			// the skip (GH-938).
			log("provisioning of '" + name + "' skipped: " + err.Error() + "; the next launch retries it")
		case withoutLive && errors.Is(err, errLiveLockUnavailable):
			// `add` and `use` go on when the live lock cannot be made (#217);
			// nothing rewrites the auth files without it, so the write waits
			// for a launch, which refuses until the lock can be made.
			log("provisioning of '" + name + "' skipped: " + err.Error() + "; the next launch that can make the lock provisions it")
		default:
			fmt.Fprintln(os.Stderr, err)
			return fail("profile setup failed for '" + name + "'")
		}
	}
	return true
}

// ValidateSharedLinks checks the links setup would refuse, without moving history.
func ValidateSharedLinks(dir string) error {
	canonical := paths.ClaudeHome()
	if paths.IsSymlink(canonical) {
		return fmt.Errorf("refusing symlinked shared store %s", canonical)
	}
	for _, d := range sharedDirs {
		if !historyShares[d] {
			if err := validateSharedDir(d, filepath.Join(canonical, d)); err != nil {
				return err
			}
		}
	}
	for _, item := range append(append([]string{}, sharedDirs...), sharedFiles...) {
		link, src := filepath.Join(dir, item), filepath.Join(canonical, item)
		if err := sharedLinkRefusal(src, link, item); err != nil {
			return err
		}
	}
	return promptHistoryCollision(filepath.Join(dir, "history.jsonl"))
}

func validateSharedDir(name, path string) error {
	fi, err := os.Stat(path)
	switch {
	case err == nil && !fi.IsDir():
		return fmt.Errorf("shared '%s' at '%s' is not a directory", name, path)
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("shared '%s' at '%s': %w", name, path, err)
	case errors.Is(err, os.ErrNotExist) && paths.Lexists(path):
		return fmt.Errorf("shared '%s' at '%s' is a dangling symlink", name, path)
	}
	return nil
}

func sharedLinkRefusal(src, link, item string) error {
	if !historyShares[item] && paths.IsSymlink(link) && resolved(link) != resolved(src) {
		return fmt.Errorf("%s points outside the shared store; link it to %s instead", link, src)
	}
	return nil
}

func setupSharedItem(src, link, item, name string, unreachable, busy bool, log, errf func(string), fail func(string) bool) bool {
	if unreachable {
		return setupUnreachableShare(src, link, item, name, busy, fail)
	}
	if err := sharedLinkRefusal(src, link, item); err != nil {
		return fail(err.Error())
	}
	if !paths.Lexists(src) {
		return true
	}
	switch {
	case paths.IsSymlink(link):
		if resolved(link) == resolved(src) {
			return true
		}
		// #177: the profile's history lives on the user's own store,
		// another disk. Its content merges into the shared store; the disk
		// keeps every file and only the profile's link is re-pointed.
		if busy {
			return true
		}
		return migrateSetupShare(src, link, item, name, log, fail)
	case paths.Lexists(link):
		return setupLocalShare(src, link, item, name, busy, log, errf, fail)
	default:
		if busy && historyShares[item] {
			return true
		}
		if !ensureSymlink(src, link) {
			return fail("could not link '" + item + "' for '" + name + "'")
		}
	}
	return true
}

func setupUnreachableShare(src, link, item, name string, busy bool, fail func(string) bool) bool {
	// #185: the store cannot be reached, so the profile keeps a real
	// dir of its own; a link into the missing store is replaced.
	if paths.IsSymlink(link) && linkTargetIs(link, src) {
		if busy {
			return true
		}
		if os.Remove(link) != nil {
			return fail("could not unlink '" + item + "' for '" + name + "'")
		}
	}
	if !paths.Lexists(link) && os.MkdirAll(link, 0o777) != nil {
		return fail("cannot create profile '" + name + "'")
	}
	return true
}

func setupLocalShare(src, link, item, name string, busy bool, log, errf func(string), fail func(string) bool) bool {
	if !paths.IsDir(link) {
		// A real profile-local FILE (a per-profile CLAUDE.md) is a deliberate override.
		log("OVERRIDE profile-local '" + item + "' kept for profile=" + name)
		return true
	}
	if busy && mergeable[item] {
		// No swap while one of the profile's sessions lives (#177).
		return true
	}
	// Finder drops these the instant a folder opens; they must not defeat the empty-dir heal.
	_ = os.Remove(link + "/.DS_Store")
	_ = os.Remove(link + "/.localized")
	nested := link + "/" + item
	if ents, _ := os.ReadDir(link); len(ents) == 1 && paths.IsSymlink(nested) && resolved(nested) == resolved(src) {
		if os.Remove(nested) != nil {
			return fail("could not remove legacy nested '" + item + "' link for '" + name + "'")
		}
	}
	if os.Remove(link) == nil {
		if !ensureSymlink(src, link) {
			return fail("could not link '" + item + "' for '" + name + "'")
		}
		return true
	}
	// A non-empty real dir where a shared link belongs: merge it into the
	// store and link. The merge copies and verifies (#177), so it works
	// with the store on another filesystem, and a failure leaves the
	// profile on its own copy — logged, never a failed launch.
	if !mergeable[item] {
		errf("shared '" + item + "' collision at '" + link + "'; nothing moved — reconcile through its owning tool")
		return fail("could not migrate profile-local '" + item + "' for '" + name + "'")
	}
	return migrateSetupShare(src, link, item, name, log, fail)
}

func migrateSetupShare(src, link, item, name string, log func(string), fail func(string) bool) bool {
	if !migrateProjects(link, src, log) {
		log("kept profile-local '" + item + "' for profile=" + name + ": the merge into the shared store did not complete; what it left behind stayed put")
		return true
	}
	if os.Symlink(src, link) != nil {
		return fail("could not migrate profile-local '" + item + "' for '" + name + "'")
	}
	return true
}

func promptHistoryCollision(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("shared 'history.jsonl' collision at '%s'; nothing moved — reconcile through its owning tool", path)
	}
	return nil
}

func setupPromptHistory(hSrc, hLink, name string, log, errf func(string), fail func(string) bool) bool {
	if err := promptHistoryCollision(hLink); err != nil {
		errf(err.Error())
		return fail("could not share history for '" + name + "'")
	}
	// Prompt history: the profile's records merge into the shared file,
	// chronologically, and the profile links at it (#177). Never while a
	// session lives — the file it appends to must not change under it.
	if !paths.Lexists(hSrc) {
		// #185: nothing creates the shared file on a home claude only ever runs
		// through ccmorph, and the link below is only made when it exists.
		if f, err := os.OpenFile(hSrc, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			f.Close()
		}
	}
	if paths.IsFile(hSrc) || paths.Lexists(hLink) {
		switch {
		case paths.IsSymlink(hLink) && resolved(hLink) == resolved(hSrc):
		case !paths.Lexists(hLink):
			if os.Symlink(hSrc, hLink) != nil {
				return fail("could not share history for '" + name + "'")
			}
		case paths.SameFile(hLink, hSrc):
			return repairSharedPromptHistory(hSrc, hLink, name, log, fail)
		default:
			if !mergeHistory(hLink, hSrc) {
				log("kept profile-local 'history.jsonl' for profile=" + name + ": the merge into the shared history did not complete; what it left behind stayed put")
				break
			}
			if os.Symlink(hSrc, hLink) != nil {
				return fail("could not share history for '" + name + "'")
			}
		}
	}
	return true
}

func repairSharedPromptHistory(hSrc, hLink, name string, log func(string), fail func(string) bool) bool {
	// #185: the shared store links at this profile's own real file.
	// Merging it would delete the link's target and leave a loop, so
	// the store path becomes the real file (copied, so another disk is
	// fine) and the profile links at it. #205: the copy is verified at
	// a temp beside the store and renamed over the store's link, so the
	// shared path always names a file; a failed copy leaves both where
	// they were — logged, never a failed launch.
	tmp := hSrc + ".ccm-repair." + strconv.Itoa(os.Getpid())
	_ = os.Remove(tmp)
	if copyVerified(hLink, tmp) != nil || os.Rename(tmp, hSrc) != nil {
		_ = os.Remove(tmp)
		log("kept profile-local 'history.jsonl' for profile=" + name + ": the shared history links at it and the copy into its place did not complete; nothing moved")
		return true
	}
	if os.Remove(hLink) != nil {
		log("kept profile-local 'history.jsonl' for profile=" + name + ": the shared history links at it and its link could not be removed; nothing moved")
		return true
	}
	if os.Symlink(hSrc, hLink) != nil {
		return fail("could not share history for '" + name + "'")
	}
	return true
}

// setupSerialize takes the profile's setup lock — the same flock rm, set and
// config hold through model-window — so two launches cannot both merge into
// the shared store, and returns its release with whether it was taken. A verb
// already running under that lock names the profile's conf in
// CCMORPH_PROFILE_LOCK_HELD and passes straight through. The lock is taken
// without waiting: a holder prompting its user must never hang a launch, so
// contention defers the merge to the next launch instead (#177).
func setupSerialize(profiles, name string) (func(), bool, error) {
	conf := filepath.Join(filepath.Dir(profiles), name+".conf")
	for _, held := range strings.Split(os.Getenv("CCMORPH_PROFILE_LOCK_HELD"), ":") {
		if held == conf {
			return func() {}, true, nil
		}
	}
	lock := paths.WriterLockPath(filepath.Dir(profiles), name)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return func() {}, false, fmt.Errorf("cannot prepare profile writer lock %s: %w", lock, err)
	}
	f, err := paths.OpenRegularFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return func() {}, false, err
	}
	if err := paths.FlockFile(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return func() {}, false, nil
		}
		return func() {}, false, fmt.Errorf("cannot take profile writer lock %s: %w", lock, err)
	}
	return func() {
		paths.FlockFile(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, true, nil
}
