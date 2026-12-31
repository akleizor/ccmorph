package store

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// ErrProfileInUse is why a rewrite of a profile's config did not run: a session
// or launch of the profile holds it, so a whole-file rewrite now would race that
// holder's own save and could lose it (#299, #861). The file is untouched.
var ErrProfileInUse = errors.New("a session or launch of the profile is open")

// errLiveLockUnavailable is why a whole-file rewrite did not run when not even
// the live lock could be made: nothing can hold a lock at that path, so nothing
// may be written through it. Only SetupProfileWithoutLive, the setup of a verb
// that goes on without the lock (`add`, `use`; #217), reads it as a skip; every
// other caller fails on it, and a launch is refused before setup by the holder
// check (GH-938).
var errLiveLockUnavailable = errors.New("the live lock could not be created")

// LiveExclusive runs fn holding profile name's live lock exclusively, across a
// whole-file read and its rename. A process that already holds the lock shared
// — a launch, a config verb — upgrades that same descriptor for the window and
// hands it back shared; a process that holds none takes one and releases it. It
// reports false when a holder outlasted the bounded wait, leaving fn unrun and
// the file untouched, with an error wrapping ErrProfileInUse; any other error
// is the lock file that could not be made (#861, #939).
func LiveExclusive(profiles, name string, fn func()) (bool, error) {
	release, err := liveExclusiveLock(profiles, name, "")
	if release == nil {
		return false, err
	}
	defer release()
	fn()
	return true, nil
}

// liveExclusiveLock is LiveExclusive's acquisition half: its release, or nil
// when the lock could not be taken. A caller that cannot hold it must not
// rename the file it guards (#939). path, when it names the file about to be
// rewritten, is carried in the contention error so a launch's skip log names
// that file; empty names the lock instead.
func liveExclusiveLock(profiles, name, path string) (func(), error) {
	return liveExclusiveLockWithin(profiles, name, path, 0)
}

func liveExclusiveLockWithin(profiles, name, path string, wait time.Duration) (func(), error) {
	lock := paths.LiveLockPath(profiles, name)
	if path == "" {
		path = lock
	}
	liveMu.Lock()
	live, held := liveFDs[lock]
	if held {
		if liveEx[lock] > 0 {
			// SetupProfile holds this profile's lock exclusively for its whole run
			// (#185); a writer's window nests inside it. Count the hold and leave
			// the descriptor exclusive — a downgrade here would open the history
			// merge to a second launch's setup (#938).
			liveEx[lock]++
			liveMu.Unlock()
			return func() {
				liveMu.Lock()
				liveEx[lock]--
				if liveEx[lock] <= 0 {
					delete(liveEx, lock)
				}
				liveMu.Unlock()
			}, nil
		}
		upgraded, restored := paths.TryUpgradeLive(live)
		if !upgraded {
			liveMu.Unlock()
			if !restored {
				ReleaseLive(profiles, name)
			}
			return nil, fmt.Errorf("%s: %w", path, ErrProfileInUse)
		}
		liveEx[lock]++
		liveMu.Unlock()
		return func() {
			liveMu.Lock()
			liveEx[lock]--
			rem := liveEx[lock]
			if rem <= 0 {
				delete(liveEx, lock)
			}
			cur, still := liveFDs[lock]
			if rem <= 0 && still && cur == live {
				paths.FlockWithin(live, syscall.LOCK_SH)
			}
			liveMu.Unlock()
		}, nil
	}
	liveMu.Unlock()
	// A caller that starts no session of this profile — a hop's check, a
	// config verb — takes its own exclusive descriptor and closes it when
	// done, never sharing or closing another goroutine's cached live fd.
	var why error
	if wait > 0 {
		live, why = paths.TakeLiveWithin(lock, syscall.LOCK_EX, wait, nil, nil)
	} else {
		live, why = paths.TakeLive(lock, syscall.LOCK_EX, nil, nil)
	}
	if live == nil {
		if errors.Is(why, paths.ErrLiveHeld) {
			return nil, fmt.Errorf("%s: another launch is rewriting the profile's config: %w", path, ErrProfileInUse)
		}
		return nil, fmt.Errorf("%s: %w: %v", lock, errLiveLockUnavailable, why)
	}
	return func() { live.Close() }, nil
}

// RewriteProfileJSON is the one read-modify-write of a JSON object file a
// session of profile name may also write — its .claude.json (ApproveKey, the
// project picker) and its settings layer (the project picker). edit changes
// the decoded document in place and reports whether it changed anything; save
// writes the changed document to path. An edit that changes nothing takes no
// lock and writes nothing. Otherwise the profile's live lock is held
// exclusively from the read to the rename: every ccmorph session holds it
// shared for its life and every whole-file writer takes it exclusively — this
// one, ApproveKey, the project picker, SeedPersonAnswers and a launch's
// provisioning — so no session, launch or second writer can write the file
// while this runs, and none of theirs is lost under it. A holder that outlasts
// the bounded wait (promise 8) leaves the file untouched and the error wraps
// ErrProfileInUse. A file that is unreadable or not a JSON object is an error,
// never guessed at.
func RewriteProfileJSON(profiles, name, path string, edit func(doc *ordjson.Obj) (bool, error), save func(path string, doc *ordjson.Obj) error) error {
	return RewriteProfileJSONWithin(profiles, name, path, 0, edit, save)
}

// RewriteProfileJSONWithin is RewriteProfileJSON with an explicit live-lock wait budget.
func RewriteProfileJSONWithin(profiles, name, path string, wait time.Duration, edit func(doc *ordjson.Obj) (bool, error), save func(path string, doc *ordjson.Obj) error) error {
	if !profile.ValidName(name) {
		return errors.New("invalid profile name: " + name)
	}
	doc, err := loadObj(path, ordjson.New())
	if err != nil {
		return err
	}
	if changed, err := edit(doc); err != nil || !changed {
		return err
	}
	var saveErr error
	fn := func() {
		doc, err := loadObj(path, ordjson.New())
		if err != nil {
			saveErr = err
			return
		}
		changed, err := edit(doc)
		if err != nil || !changed {
			saveErr = err
			return
		}
		saveErr = save(path, doc)
	}
	var ok bool
	if wait > 0 {
		var release func()
		release, err = liveExclusiveLockWithin(profiles, name, "", wait)
		if release != nil {
			defer release()
			fn()
			ok = true
		}
	} else {
		ok, err = LiveExclusive(profiles, name, fn)
	}
	if !ok {
		return err
	}
	return saveErr
}

// errChangedUnderWrite is why RewriteWhileOpen gave up: another writer changed
// the file between every read and the rename that would have replaced it.
var errChangedUnderWrite = errors.New("the file kept changing while it was being rewritten")

// RewriteWhileOpen is the picker's rewrite of a file an open session of the
// profile may also write, for when that session's live lock rules out
// RewriteProfileJSON: it reads, edits and writes a temp, and renames it over the
// file only when the file is still the one it read; a write that landed in
// between starts the pass again (#1113). Only keys ccmorph owns may be edited
// this way. An edit that changes nothing, or a file not there, writes nothing.
func RewriteWhileOpen(path string, edit func(doc *ordjson.Obj) bool) error {
	for attempt := 0; attempt < paths.LiveLockTries; attempt++ {
		before, err := os.Stat(path)
		if os.IsNotExist(err) {
			return nil // nothing generated yet: the next launch with the lock free composes it
		}
		if err != nil {
			return err
		}
		doc, err := loadObj(path, nil)
		if err != nil {
			return err
		}
		if !edit(doc) {
			return nil
		}
		err = paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".proj.*", Data: ordjson.Marshal(doc, true),
			Mode: 0o600, Guard: func() error {
				after, err := os.Stat(path)
				if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) ||
					after.Size() != before.Size() {
					return errChangedUnderWrite
				}
				return nil
			}})
		if !errors.Is(err, errChangedUnderWrite) {
			return err
		}
	}
	return errChangedUnderWrite
}
