package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// liveFDs holds one lock descriptor per profile live lock path for the life of
// the process (#185). liveEx counts this process's nested exclusive holds of
// each path: SetupProfile keeps one over its whole run, and a whole-file
// writer's window nests inside it, so the descriptor stays exclusive until
// the outer hold ends (#938).
var (
	liveMu  sync.Mutex
	liveFDs = map[string]*os.File{}
	liveEx  = map[string]int{}
)

// ReleaseLive drops the live lock this process holds for the profile, so a
// hopped-away profile does not read as live for the rest of the process's life
// (#205). Releasing one this process does not hold is a no-op.
func ReleaseLive(profiles, name string) {
	lock := paths.LiveLockPath(profiles, name)
	liveMu.Lock()
	defer liveMu.Unlock()
	if f, ok := liveFDs[lock]; ok {
		f.Close()
		delete(liveFDs, lock)
	}
	delete(liveEx, lock)
}

// LiveFile is the descriptor this process holds for the profile's live lock,
// or nil when it holds none. A whole-file writer run in this process — the
// project picker's rewrite, the settings fold — upgrades that same descriptor
// instead of opening a second one: flock locks the open file description, so a
// fresh descriptor would wait on this process's own shared lock (#939).
func LiveFile(profiles, name string) *os.File {
	liveMu.Lock()
	defer liveMu.Unlock()
	return liveFDs[paths.LiveLockPath(profiles, name)]
}

// RemoveLive takes a profile's live lock file away with the profile (GH-837).
// It drops this process's own hold first, then removes the file only when no
// other process holds it: a running launch's lock is its cover (#185), and
// unlinking it would let the next launch make a second lock beside the one
// still held. Locking a file the path no longer names is not a hold on the
// path, so the descriptor is checked against the path before the unlink and
// the take starts again on whatever the path names now. nil when the file is
// gone (removed now, or never there); paths.ErrLiveHeld when another process holds
// it; the open error otherwise. A symlink at the path is removed without being
// followed: HoldLive never takes a lock through one, so it covers no launch.
// Removals take turns under one guard (liveRemovalGuardPath), so what one saw
// at the path is still there when it unlinks it (GH-837).
func RemoveLive(profiles, name string) error {
	return removeLive(profiles, name, nil, nil)
}

func removeLive(profiles, name string, afterOpen, beforeLinkRemove func()) error {
	return removeLiveWithin(profiles, name, paths.LockWait, afterOpen, beforeLinkRemove)
}

func removeLiveWithin(profiles, name string, wait time.Duration, afterOpen, beforeLinkRemove func()) error {
	ReleaseLive(profiles, name)
	lock := paths.LiveLockPath(profiles, name)
	if !paths.Lexists(lock) {
		return nil // never there: nothing to remove, and nothing made to learn it
	}
	unguard, err := guardLiveRemovalWithin(profiles, wait)
	if err != nil {
		return err
	}
	defer unguard()
	for attempt := 0; attempt < paths.LiveLockTries; attempt++ {
		f, err := paths.OpenRegularFile(lock, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0)
		if os.IsNotExist(err) {
			return nil // removed, or never there
		}
		if paths.IsLinkErr(err) {
			// A link, dangling or not, is never a live lock (GH-837): it goes
			// with the profile, or rm would offer it again on every run.
			if beforeLinkRemove != nil {
				beforeLinkRemove()
			}
			if rerr := os.Remove(lock); rerr != nil && !os.IsNotExist(rerr) {
				return rerr
			}
			return nil
		}
		if err != nil {
			return err
		}
		if afterOpen != nil {
			afterOpen()
		}
		if paths.FlockFile(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			f.Close()
			return paths.ErrLiveHeld
		}
		if !paths.LockNamesPath(f, lock) {
			// What this descriptor locks is no longer what the path names:
			// unlinking the path would take away someone else's lock (#837).
			f.Close()
			continue
		}
		err = os.Remove(lock)
		f.Close()
		return err
	}
	return paths.ErrLiveReplaced
}

// liveRemovalGuardPath names the one lock every RemoveLive holds from its first
// look at a live lock path to its unlink (GH-837). Only RemoveLive removes what
// sits at a live lock path, and a launch makes a lock only where nothing sits,
// so with removals taken one at a time what a removal saw is still there when
// it unlinks: two rm runs that both saw a link can no longer let the second
// clear it, a launch make a lock there, and the first unlink that lock. It is
// one file for the whole state dir and is never removed, since unlinking a
// held lock file is the race it closes. The leading dot keeps it apart from
// every <name>.live and <name>.lock: a profile name never starts with one.
func liveRemovalGuardPath(profiles string) string {
	return paths.LockFilePath(filepath.Dir(profiles), ".live-removal")
}

// guardLiveRemovalWithin takes the removal guard within wait and returns its release.
func guardLiveRemovalWithin(profiles string, wait time.Duration) (func(), error) {
	lock := liveRemovalGuardPath(profiles)
	f, err := paths.OpenRegularFile(lock, os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := paths.FlockContext(ctx, int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("profile removal lock %s is busy", lock)
	}
	return func() { f.Close() }, nil
}

// HoldLive takes the profile's live lock shared and keeps it for the life of
// the process. The launcher calls it before a session starts, so the lock covers
// the session from before claude writes sessions/<pid>.json until claude exits:
// a setup that samples the pid list in that window cannot see it and must not
// merge under it. A launch that finds the lock held exclusively waits, with a
// line in the log, for that merge to finish — a merge is file I/O only and
// never a prompt, so the wait is brief. The descriptor is cached per lock path,
// so repeated calls in one process share it (an exclusive take is an upgrade of
// this same descriptor). A nil file means the lock could not be taken, and the
// returned error names why — paths.ErrLiveHeld for a holder that outlasted the wait,
// the failure of making or opening the lock file otherwise — so the caller that
// must refuse to start the session rather than run it through the window #185
// covers (#205) can say which of the two it was (#217).
func HoldLive(profiles, name string, log func(string)) (*os.File, error) {
	return holdLive(profiles, name, log, nil)
}

// HoldLiveWithin is HoldLive with an explicit contention wait budget.
func HoldLiveWithin(profiles, name string, wait time.Duration, log func(string)) (*os.File, error) {
	return holdLiveWithin(profiles, name, log, nil, wait)
}

func holdLive(profiles, name string, log func(string), afterOpen func()) (*os.File, error) {
	return holdLiveWithin(profiles, name, log, afterOpen, paths.LockWait)
}

func holdLiveWithin(profiles, name string, log func(string), afterOpen func(), wait time.Duration) (*os.File, error) {
	lock := paths.LiveLockPath(profiles, name)
	liveMu.Lock()
	defer liveMu.Unlock()
	if f, ok := liveFDs[lock]; ok {
		return f, nil
	}
	var waiting func()
	if log != nil {
		waiting = func() { log("waiting for another launch of '" + name + "' to finish linking its shared history") }
	}
	f, err := paths.TakeLiveWithin(lock, syscall.LOCK_SH, wait, waiting, afterOpen)
	if err != nil {
		return nil, err // paths.ErrLiveHeld is a stuck holder: the caller must not start a session (#205)
	}
	liveFDs[lock] = f
	return f, nil
}

// liveSessions lists the pids of the sessions recorded under the profile's
// config dir that still run; Claude Code writes one sessions/<pid>.json per
// session. A record left behind by a crashed session can name a pid that has
// since been recycled: that reads as busy, which only defers the merge (#177).
// EPERM is an existing process of another user and counts the same way.
func liveSessions(dir string) []int {
	ents, err := os.ReadDir(filepath.Join(dir, "sessions"))
	if err != nil {
		return nil
	}
	var live []int
	for _, e := range ents {
		pid, err := strconv.Atoi(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil || pid <= 0 {
			continue
		}
		if proc.Probe(pid) != proc.Gone {
			live = append(live, pid)
		}
	}
	return live
}

func pidsText(pids []int) []string {
	out := make([]string, len(pids))
	for i, p := range pids {
		out[i] = strconv.Itoa(p)
	}
	return out
}
