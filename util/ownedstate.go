package util

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

// WriteOwnerRecord records the process that owns a private state directory:
// the kernel's mark of when it started beside its pid, as a private session
// view records claude (#218). The owner writes this before placing any data in
// the directory, and a sweeper removes the directory only when the pid is gone
// or now names a process with another start mark. A missing mark stays
// cannot-tell and holds while the pid lives.
func WriteOwnerRecord(dir string, pid int) error {
	if pid <= 0 {
		return errors.New("owner pid must be positive")
	}
	if mark, ok := ProcStartToken(pid); ok {
		if err := os.WriteFile(filepath.Join(dir, privateOwnerStart), []byte(mark), 0o600); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, privateOwner), []byte(strconv.Itoa(pid)), 0o600); err != nil {
		return err
	}
	return nil
}

// SweepOwnedStateDirs removes direct child directories of root that are at
// least minAge old and whose owner record names a dead process or a pid the OS
// has recycled to a process with a different kernel start mark. It follows the
// same identity rule as GCStale's private view sweep: a directory with no
// readable owner, an unreadable/empty mark, a pid the table cannot place
// (Unknown), or a live owner whose start mark matches is kept. It never uses
// command-line words or filesystem mtime as identity.
func SweepOwnedStateDirs(root string, minAge time.Duration) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		d := filepath.Join(root, e.Name())
		fi, err := os.Lstat(d)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || now.Sub(fi.ModTime()) < minAge {
			continue
		}
		b, err := os.ReadFile(filepath.Join(d, privateOwner))
		if err != nil {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			continue
		}
		switch proc.Probe(pid) {
		case proc.Unknown:
			continue // may be the live owner: never take private state on a guess
		case proc.Alive:
			want, merr := os.ReadFile(filepath.Join(d, privateOwnerStart))
			cur, ok := ProcStartToken(pid)
			if merr != nil || strings.TrimSpace(string(want)) == "" || !ok || cur == strings.TrimSpace(string(want)) {
				continue // the owner lives, or cannot-tell
			}
		}
		_ = os.RemoveAll(d)
	}
}
