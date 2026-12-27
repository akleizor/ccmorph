package util

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

// Test seams: the two calls whose failures the migration tests must provoke.
var (
	rename  = os.Rename
	symlink = os.Symlink
)

// MigrateProfileHome moves a legacy ~/.claude-profiles into the state root under a
// lock. moved reports a move, which the caller announces; the error is the
// message to show.
func MigrateProfileHome(legacy, target string) (moved bool, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("ccmorph: profile directory migration incomplete: %v", err)
		}
	}()
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return false, err
	}
	if paths.IsSymlink(parent) {
		return false, errors.New("refusing symlinked state root")
	}
	lock := filepath.Join(parent, ".profile-home-migration.lock")
	fd, err := syscall.Open(lock, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return false, &os.PathError{Op: "open", Path: lock, Err: err}
	}
	defer syscall.Close(fd)
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := flockFile(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK {
			return false, err
		}
		if !time.Now().Before(deadline) {
			return false, errors.New("another profile migration is still running; retry shortly")
		}
		time.Sleep(50 * time.Millisecond)
	}
	switch {
	case paths.IsSymlink(legacy):
		if paths.Resolve(legacy) != paths.Resolve(target) || !paths.IsDir(target) || paths.IsSymlink(target) {
			return false, errors.New("legacy profile link points elsewhere; nothing moved")
		}
	case paths.Exists(legacy):
		if !paths.IsDir(legacy) || paths.Exists(target) || paths.IsSymlink(target) {
			return false, errors.New("both profile locations exist or are not directories; nothing moved")
		}
		// Rename on the same filesystem: never copy credentials or merge homes.
		if err := rename(legacy, target); err != nil {
			return false, err
		}
		if err := symlink(target, legacy); err != nil {
			if !paths.Exists(legacy) && !paths.IsSymlink(legacy) {
				rename(target, legacy)
			}
			return false, err
		}
		return true, nil
	}
	return false, nil
}
