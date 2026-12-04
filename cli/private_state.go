package cli

import (
	"crypto/sha256"
	"encoding/hex"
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

// This file owns the two answers #1209 was missing: who owns a name while a
// verb is making or removing it, and where a name's leftover private state is
// visible. The name mutex is coordination only — it holds no data, names no
// pid, and is never recovery information; the recovery information is the
// private state itself, which only `rm` reviews and removes.

// errNameBusy: another verb holds this name's mutex. It is not a leftover and
// never points at rm: the holder is working, not crashed (a holder that died
// releases the flock with its process, unless a sign-in child still carries
// the descriptor — and that child is still signing in, not abandoned).
var errNameBusy = errors.New("the name is held by another command")

// nameBusyInner is the busy name's answer where the surface around it has
// already printed the name — list's row and inspect's refusal.
func nameBusyInner() string {
	return "being added, removed or renamed right now — try again in a moment"
}

// nameBusyMsg is the one answer a busy name gets from add, rm and mv: try
// again, and touch nothing meanwhile.
func nameBusyMsg(name string) string {
	return "'" + name + "' is " + nameBusyInner()
}

// nameLockKey is the mutex file's name for a profile name: SHA-256 hex of the
// ASCII case-folded name. The fold is what makes `GW` collide with the running
// `gw` add on any filesystem — the collision must not depend on the volume
// ignoring case; the hash keeps every name, including a legacy-length one,
// one stable short file name.
func nameLockKey(name string) string {
	b := []byte(name)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// nameLock is the held per-name mutex. It is a mutex, not recovery data: no
// secrets and no pids inside, never unlinked (unlinking a held lock is the
// race #837 closed), and never explicitly unlocked — the last descriptor
// closing releases the flock. A sign-in child carries a duplicate through
// ExtraFiles, so a parent killed without cleanup leaves the name busy for as
// long as its sign-in child runs (#1209).
type nameLock struct{ f *os.File }

func (nl *nameLock) file() *os.File {
	if nl == nil {
		return nil
	}
	return nl.f
}

func (nl *nameLock) release() {
	if nl != nil && nl.f != nil {
		nl.f.Close()
	}
}

func nameLockProblem(err error) string {
	return "cannot use the name mutex; retry after resolving: " + err.Error()
}

func invalidNameLock(path string) error {
	return fmt.Errorf("name lock %s is not a regular file — move that entry aside and retry", path)
}

func (l *launcher) nameLockPath(name string) (string, error) {
	dir := filepath.Join(l.dir, ".name-locks")
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return "", fmt.Errorf("name lock directory %s is not a real directory — move that entry aside and retry", dir)
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return filepath.Join(dir, nameLockKey(name)), nil
}

// openNameLock is shared by the taker and the read-only probe. The precheck
// rejects special files without opening them; the flags and descriptor check
// cover a replacement between Lstat and OpenFile.
func openNameLock(path string, flags int) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, invalidNameLock(path)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if beforeNameLockOpen != nil {
		beforeNameLockOpen()
	}
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		if paths.IsLinkErr(err) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.EISDIR) {
			return nil, invalidNameLock(path)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, invalidNameLock(path)
	}
	return f, nil
}

// beforeNameLockOpen lets tests replace a leaf between Lstat and open.
var beforeNameLockOpen func()

// takeNameLock waits only for a bounded flock and verifies the live pathname
// before authorizing a mutation.
func (l *launcher) takeNameLock(name string) (*nameLock, error) {
	path, err := l.nameLockPath(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < paths.LiveLockTries; attempt++ {
		f, err := openNameLock(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY)
		if err != nil {
			return nil, err
		}
		held := paths.FlockWithin(f, syscall.LOCK_EX)
		if !paths.LockNamesPath(f, path) {
			f.Close()
			continue
		}
		if !held {
			f.Close()
			return nil, errNameBusy
		}
		return &nameLock{f: f}, nil
	}
	return nil, fmt.Errorf("name lock %s keeps changing — try again once it is stable", path)
}

// takeNameLocks takes the mutex for each name once, in canonical key order, so
// two renames reaching the same pair never hold one and wait for the other in
// opposite orders. On failure every mutex already taken is released.
func (l *launcher) takeNameLocks(names ...string) ([]*nameLock, error) {
	keys := make([]string, 0, len(names))
	taken := map[string]bool{}
	for _, n := range names {
		k := nameLockKey(n)
		if !taken[k] {
			taken[k] = true
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	byKey := map[string]string{}
	for _, n := range names {
		if _, ok := byKey[nameLockKey(n)]; !ok {
			byKey[nameLockKey(n)] = n
		}
	}
	var held []*nameLock
	for _, k := range keys {
		nl, err := l.takeNameLock(byKey[k])
		if err != nil {
			for _, h := range held {
				h.release()
			}
			return nil, err
		}
		held = append(held, nl)
	}
	return held, nil
}

// probeNameLock never creates state or waits for a holder. A malformed or
// unproved lock is not the same as an absent one: rm would refuse it too.
func (l *launcher) probeNameLock(name string) error {
	path, err := l.nameLockPath(name)
	if err != nil {
		return err
	}
	f, err := openNameLock(path, os.O_RDONLY)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if !paths.LockNamesPath(f, path) {
		return fmt.Errorf("name lock %s changed — try again once it is stable", path)
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errNameBusy
	}
	return err
}

// authRootProblem is the sentence a verb says when the auth root itself is a
// symlink: the root is the problem, and no removal of a name under it can be
// performed without following the link, so none is offered. "" when the root
// is safe.
func (l *launcher) authRootProblem() string {
	root := filepath.Join(l.dir, "auth")
	if paths.IsSymlink(root) {
		return "auth directory root is a symlink, refusing: " + root
	}
	return ""
}

// leftoverPrivateState reports whether the name has private state that blocks
// a new add: a profile home or a provider auth directory without its conf.
// Lstat only — a leaf that is a symlink is still a blocker and still removed
// as a link, never through it — and never read through a symlinked auth root.
func (l *launcher) leftoverPrivateState(name string) bool {
	if paths.Lexists(filepath.Join(l.profileDirs, name)) {
		return true
	}
	auth := l.leftoverAuthPath(name)
	return auth != "" && paths.Lexists(auth)
}

// leftoverAuthPath is empty when recovery must not enter the auth root.
// The leaf itself may be a symlink: it is reviewed and removed as a link.
func (l *launcher) leftoverAuthPath(name string) string {
	if l.authRootProblem() != "" {
		return ""
	}
	return filepath.Join(l.dir, "auth", name)
}

// signInProgressLine is the one recovery sentence an unfinished sign-in is
// named by, spelled once for every surface that shows it: `list`'s row and
// `inspect`'s refusal name the same name and the same command (#1209,
// INTENT promise 8).
func signInProgressLine(name string) string {
	return "sign-in not finished — ccmorph rm " + name
}

// recoveryLine is the sentence list and inspect print for a name with
// leftover private state, chosen exactly as add's preflight chooses it:
// while another command owns the name the honest recovery is the wait —
// an rm started now would only be refused as busy — and once the name is
// free it is the review (#1209: the surfaces must not advertise a command
// that refuses the very name they name, INTENT promise 8).
func (l *launcher) recoveryLine(name string) string {
	if err := l.probeNameLock(name); errors.Is(err, errNameBusy) {
		return nameBusyInner()
	} else if err != nil {
		return nameLockProblem(err)
	}
	return signInProgressLine(name)
}

// leftoverPrivateStateMsg is add's refusal of a name an abandoned sign-in
// holds: it names the same recovery command (#1209).
func leftoverPrivateStateMsg(name string) string {
	return "leftover private state for '" + name + "'; run ccmorph rm " + name + " to review and remove it, or choose another name"
}

// unfinishedName is the predicate list's row and inspect's refusal share: a
// valid name, no conf path at all (even an invalid saved conf owns its own
// diagnosis), no saved conf whose name differs only by letter case, and
// private state that blocks add.
func (l *launcher) unfinishedName(name string) bool {
	if !profile.ValidName(name) || paths.Lexists(l.conf(name)) || l.caseTwin(name) != "" {
		return false
	}
	return l.leftoverPrivateState(name)
}

// unfinishedNames lists every name that blocks add with leftover private
// state: only the direct entries of the profiles root and, when it is not a
// symlink, the auth root. The lock directories are never listed (they are
// coordination, and lock-only state does not block add), and nothing under a
// linked auth root is enumerated or read (#1209).
func (l *launcher) unfinishedNames() []string {
	var out []string
	seen := map[string]bool{}
	for _, root := range []string{l.profileDirs, filepath.Join(l.dir, "auth")} {
		if root != l.profileDirs && paths.IsSymlink(root) {
			continue // a linked auth root is never traversed
		}
		ents, err := os.ReadDir(root)
		if err != nil {
			continue // no root: nothing under it can block anything
		}
		for _, e := range ents {
			n := e.Name()
			if n == "" || strings.HasPrefix(n, ".") || seen[n] {
				continue
			}
			seen[n] = true
			if l.unfinishedName(n) {
				out = append(out, n)
			}
		}
	}
	slices.Sort(out)
	return out
}
