package ctxwindow

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
)

// lockProfilePath is ProfilePath for profile-lock acquisition. rm is the one
// verb that takes the pre-#373 range (#449), so the lock must take the name
// removal can address; a name past the storable bound is still refused. A name
// the validator refuses is removable too once a conf on disk spells it exactly
// — the skipped conf every listing prints a delete hint for (GH-915) — and only
// such an exact on-disk entry answers: a word holding a separator, or one no
// .conf names, is still refused. Every other command keeps ValidProfileName (#551).
func lockProfilePath(name string) (string, error) {
	if profile.RemovableName(name) || stateConfExists(name) {
		return profilePath(name), nil
	}
	return "", errors.New("invalid profile name")
}

// stateConfExists is whether <name> is exactly the base name of a .conf in the
// state directory — the scanner's own view (its Glob answers directories and
// links too), minus a directory spelled like a conf, which no verb reaches
// through. The name is taken as one literal entry: a separator or traversal in
// it can never name a conf.
func stateConfExists(name string) bool {
	if !profile.OwnStateName(name) {
		return false
	}
	fi, err := os.Lstat(filepath.Join(StateDir(), name+".conf"))
	return err == nil && !fi.IsDir()
}

// lockName is the conf's lock file path, kept out of the state root's listing.
func lockName(conf string) string {
	dir, name := filepath.Split(conf)
	return filepath.Join(dir, ".locks", strings.TrimSuffix(name, ".conf")+".lock")
}

// lockPath is lockName with the .locks directory made first.
func lockPath(conf string) (string, error) {
	lock := lockName(conf)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return "", err
	}
	return lock, nil
}

// heldLock reports whether this process already holds conf's lock: either the
// same conf path is named in CCMORPH_PROFILE_LOCK_HELD, or a named conf's lock
// file and this one are one file on disk (macOS ignores letter case, so
// work2.conf and Work2.conf can share .locks/work2.lock). Taking that file
// again would wait forever on ourselves.
func heldLock(conf string) bool {
	lock, err := os.Stat(lockName(conf))
	for _, held := range strings.Split(os.Getenv("CCMORPH_PROFILE_LOCK_HELD"), ":") {
		if held == "" {
			continue
		}
		if held == conf {
			return true
		}
		if err == nil {
			if other, err := os.Stat(lockName(held)); err == nil && os.SameFile(lock, other) {
				return true
			}
		}
	}
	return false
}

// profileLock runs fn holding the profile's lock; a caller that already holds
// it (CCMORPH_PROFILE_LOCK_HELD) passes straight through.
func profileLock(profile string, fn func() error) error {
	_, err := ProfileLockCtx(context.Background(), profile, fn)
	return err
}

// ProfileLockCtx is profileLock for a caller with a deadline: it stops waiting
// at ctx.Done and reports whether fn ran. A lock held by another ccmorph must
// not make a run outlive the deadline that asked it to write. Cancellation that
// lands while the lock is being taken cancels the callback too, not only the
// wait: a free flock can succeed after ctx.Done.
func ProfileLockCtx(ctx context.Context, profile string, fn func() error) (bool, error) {
	path, err := ProfilePath(profile)
	if err != nil {
		return false, err
	}
	ran := func() (bool, error) {
		if ctx.Err() != nil {
			return false, nil
		}
		return true, fn()
	}
	if heldLock(path) {
		return ran()
	}
	// The lock holds no configuration data; its inode stays stable across remove/recreate.
	lock, err := lockPath(path)
	if err != nil {
		return false, err
	}
	f, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := flockCtx(ctx, f); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}
	return ran()
}

// AcquireProfileLocks acquires exclusive locks for every named profile in
// sorted order, deduplicating names that resolve to the same lock file (for
// example, case twins on a case-insensitive volume). It returns the formatted
// CCMORPH_PROFILE_LOCK_HELD value and a release function callers must invoke.
func AcquireProfileLocks(names []string) (heldEnv string, release func(), err error) {
	set := make(map[string]struct{}, len(names))
	for _, p := range names {
		set[p] = struct{}{}
	}
	var locks []*os.File
	var taken []os.FileInfo
	closeAll := func() {
		for _, f := range locks {
			f.Close()
		}
	}
	var held []string
	for _, profile := range slices.Sorted(maps.Keys(set)) {
		path, err := lockProfilePath(profile)
		if err != nil {
			closeAll()
			return "", nil, err
		}
		held = append(held, path)
		if heldLock(path) {
			continue
		}
		lock, err := lockPath(path)
		if err != nil {
			closeAll()
			return "", nil, err
		}
		f, err := os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			closeAll()
			return "", nil, err
		}
		locks = append(locks, f)
		fi, err := f.Stat()
		if err != nil {
			closeAll()
			return "", nil, err
		}
		again := false
		for _, prev := range taken {
			if os.SameFile(fi, prev) {
				again = true
				break
			}
		}
		if again { // one lock file reached under two names: already held
			continue
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			closeAll()
			return "", nil, err
		}
		taken = append(taken, fi)
	}
	return strings.Join(held, ":"), closeAll, nil
}

// flockCtx takes an exclusive flock, polling only when the caller has a
// deadline to honour: without one it blocks exactly as before.
func flockCtx(ctx context.Context, f *os.File) error {
	if ctx.Done() == nil {
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if err != syscall.EWOULDBLOCK {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
