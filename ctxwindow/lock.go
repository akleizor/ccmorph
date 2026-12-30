package ctxwindow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// lockProfilePath also accepts legacy removable names and exact on-disk names
// that the normal profile gate rejects, so they remain removable.
func lockProfilePath(name string) (string, error) {
	if profile.RemovableName(name) || stateConfExists(name) {
		return profilePath(name), nil
	}
	return "", errors.New("invalid profile name")
}

// stateConfExists checks for an exact non-directory entry, never a traversal.
func stateConfExists(name string) bool {
	if !profile.OwnStateName(name) {
		return false
	}
	fi, err := os.Lstat(filepath.Join(paths.ProfileRoot(), name+".conf"))
	return err == nil && !fi.IsDir()
}

// lockName is the conf's lock file path, kept out of the state root's listing.
func lockName(conf string) string {
	dir, name := filepath.Split(conf)
	return paths.WriterLockPath(dir, strings.TrimSuffix(name, ".conf"))
}

// lockPath is lockName with the .locks directory made first.
func lockPath(conf string) (string, error) {
	lock := lockName(conf)
	if err := os.MkdirAll(filepath.Dir(lock), 0o700); err != nil {
		return "", err
	}
	return lock, nil
}

// Lock files outlive profiles so a remove/recreate keeps the same lock inode.
func openLock(conf string) (*os.File, error) {
	lock, err := lockPath(conf)
	if err != nil {
		return nil, err
	}
	return paths.OpenRegularFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

// heldLock recognizes inherited locks by name or inode, including macOS case twins.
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

// ProfileLockCtx runs fn under the profile lock unless canceled first. It
// checks cancellation even after flock succeeds and reports whether fn ran.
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
	f, err := openLock(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	wait, cancel := context.WithTimeout(ctx, paths.LockWait)
	defer cancel()
	if err := paths.FlockContext(wait, int(f.Fd()), syscall.LOCK_EX); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, fmt.Errorf("%s: %w", f.Name(), err)
	}
	return ran()
}

// AcquireProfileLocks acquires exclusive locks for every named profile in
// sorted order, deduplicating names that resolve to the same lock file (for
// example, case twins on a case-insensitive volume). It returns the formatted
// CCMORPH_PROFILE_LOCK_HELD value and a release function callers must invoke.
func AcquireProfileLocks(names []string) (heldEnv string, release func(), err error) {
	names = slices.Clone(names)
	slices.Sort(names)
	var locks []*os.File
	var taken []os.FileInfo
	closeAll := func() {
		for _, f := range locks {
			f.Close()
		}
	}
	defer func() {
		if err != nil {
			closeAll()
		}
	}()
	var held []string
	for _, profile := range slices.Compact(names) {
		path, err := lockProfilePath(profile)
		if err != nil {
			return "", nil, err
		}
		held = append(held, path)
		if heldLock(path) {
			continue
		}
		f, err := openLock(path)
		if err != nil {
			return "", nil, err
		}
		locks = append(locks, f)
		fi, err := f.Stat()
		if err != nil {
			return "", nil, err
		}
		if slices.ContainsFunc(taken, func(prev os.FileInfo) bool { return os.SameFile(fi, prev) }) {
			continue // same lock inode under a different name
		}
		if !paths.FlockWithin(f, syscall.LOCK_EX) {
			return "", nil, fmt.Errorf("%s: lock busy", f.Name())
		}
		taken = append(taken, fi)
	}
	return strings.Join(held, ":"), closeAll, nil
}
