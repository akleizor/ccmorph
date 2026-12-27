package ctxwindow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/profile"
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

// Lock files outlive profiles so a remove/recreate keeps the same lock inode.
func openLock(conf string) (*os.File, error) {
	lock, err := lockPath(conf)
	if err != nil {
		return nil, err
	}
	return os.OpenFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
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
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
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
