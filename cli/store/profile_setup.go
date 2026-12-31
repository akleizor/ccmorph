package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// ProfileOK reports whether the profile is fully provisioned (auth files, its
// shared links or local overrides in place), so a launch needs no lock and no write.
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
		if !realSharedOverride(link) && (!paths.IsDir(src) || !linkResolvesTo(link, src)) {
			return false
		}
	}
	if !sharedFileLinksOK(dir, canonical) {
		return false
	}
	history := dir + "/history.jsonl"
	if !paths.IsRegular(history) && (!paths.IsFile(canonical+"/history.jsonl") || !linkResolvesTo(history, canonical+"/history.jsonl")) {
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
// check inside it: shared history links are never changed under a live session.
func SetupProfile(profiles, name, kind string, log, errf func(string)) bool {
	return setupProfile(profiles, name, kind, false, log, errf, paths.LockWait)
}

// SetupProfileWithin is SetupProfile with an explicit live-lock wait budget.
func SetupProfileWithin(profiles, name, kind string, wait time.Duration, log, errf func(string)) bool {
	return setupProfile(profiles, name, kind, false, log, errf, wait)
}

// SetupProfileWithoutLive is SetupProfile for a verb that goes on when the
// profile's live lock cannot be made (`add`, `use`; #217). Every refusal is
// SetupProfile's; only an auth-file write that needed that lock is skipped and
// logged. No session starts without the lock, and the launch that can make it
// provisions the files first (ProvisionOK, GH-938).
func SetupProfileWithoutLive(profiles, name, kind string, log, errf func(string)) bool {
	return setupProfile(profiles, name, kind, true, log, errf, paths.LockWait)
}

// SetupProfileWithoutLiveWithin is SetupProfileWithoutLive with an explicit live-lock wait budget.
func SetupProfileWithoutLiveWithin(profiles, name, kind string, wait time.Duration, log, errf func(string)) bool {
	return setupProfile(profiles, name, kind, true, log, errf, wait)
}

// setupProfile is SetupProfile; withoutLive marks SetupProfileWithoutLive.
func setupProfile(profiles, name, kind string, withoutLive bool, log, errf func(string), wait time.Duration) bool {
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
	live, liveErr := holdLiveWithin(profiles, name, log, nil, wait)
	releaseExclusive := setupUpgradeLive(profiles, name, live, serialized, log)
	if releaseExclusive != nil {
		defer releaseExclusive()
	}
	busy := setupHistoryBusy(dir, name, serialized, lockErr, releaseExclusive != nil, liveErr, log)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return fail("cannot create profile '" + name + "' at '" + dir + "': " + err.Error())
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
				return fail("cannot prepare shared '" + d + "' at '" + src + "' for '" + name + "': " + err.Error())
			}
			unreachable[d] = true
			log("shared '" + d + "' at '" + src + "' cannot be reached; profile '" + name + "' stays on its own '" + d + "'")
		}
	}
	// Best effort: mkdir already set the mode, and a filesystem refusing chmod must
	// not brick provisioning. Only the profile's own dir: ~/.claude is Claude Code's,
	// and its mode is the user's to set.
	_ = os.Chmod(dir, 0o700)
	var provErr error
	if wait == paths.LockWait {
		provErr = provisionProfile(dir, kind)
	} else {
		provErr = provisionProfileWithin(dir, kind, wait)
	}
	if err := provErr; err != nil {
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
	for _, item := range append(append([]string{}, sharedDirs...), sharedFiles...) {
		if !setupSharedItem(canonical+"/"+item, dir+"/"+item, item, name, unreachable[item], busy, log, fail) {
			return false
		}
	}
	if !busy && !setupPromptHistory(canonical+"/history.jsonl", dir+"/history.jsonl", name, fail) {
		return false
	}
	return true
}

func setupUpgradeLive(profiles, name string, live *os.File, serialized bool, log func(string)) func() {
	// #185: history links are changed only while this launch is the sole holder of the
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
		// The exclusive hold covers the whole setup, history link updates included.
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
	// never a failed launch.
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

// ValidateSharedLinks checks the links setup would refuse, without changing history.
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

func setupSharedItem(src, link, item, name string, unreachable, busy bool, log func(string), fail func(string) bool) bool {
	if unreachable {
		// Keep a real profile-local directory when the store is unreachable (#185).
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
	if err := sharedLinkRefusal(src, link, item); err != nil {
		return fail(err.Error())
	}
	if !paths.Lexists(src) {
		return true
	}
	if realSharedOverride(link) {
		log("OVERRIDE profile-local '" + item + "' kept for profile=" + name)
		return true
	}
	if !paths.Lexists(link) && !(busy && historyShares[item]) && !ensureSymlink(src, link) {
		return fail("could not link '" + item + "' for '" + name + "'")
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

func setupPromptHistory(src, link, name string, fail func(string) bool) bool {
	if err := promptHistoryCollision(link); err != nil {
		return fail(err.Error())
	}
	exists := paths.Lexists(link)
	if exists && !linkResolvesTo(link, src) {
		return true
	}
	// Claude may only ever run through ccmorph, so create the shared file if absent.
	if f, err := os.OpenFile(src, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		f.Close()
	}
	if !exists && paths.IsFile(src) && !ensureSymlink(src, link) {
		return fail("could not share history for '" + name + "'")
	}
	return true
}

// setupSerialize takes the profile's setup lock — the same flock rm, set and
// config hold through model-window — so two launches cannot both prepare
// shared links, and returns its release with whether it was taken. A verb
// already running under that lock names the profile's conf in
// CCMORPH_PROFILE_LOCK_HELD and passes straight through. The lock is taken
// without waiting: a holder prompting its user must never hang a launch, so
// contention defers shared history setup to the next launch instead (#177).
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
