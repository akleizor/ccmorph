package util

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// SharedDaemon is the record basename and the users lock for one acquisition.
// The bridge and adapter supply their own record fields and stop policy.
type SharedDaemon struct {
	State string
	Users *os.File
}

func (d SharedDaemon) MutexPath() string { return d.State + ".lock" }
func (d SharedDaemon) UsersPath() string { return d.State + ".users" }

// Acquire takes the mutex first, then the users lock, honouring ctx
// cancellation while waiting on a contested lock. The caller closes any
// returned mutex, even if the users lock fails. A bridge samples existing
// holders before taking its own shared lock.
func (d SharedDaemon) Acquire(ctx context.Context, checkHolders bool) (mu, users *os.File, held bool, err error) {
	ctx, cancel := boundedLockContext(ctx)
	defer cancel()
	mu, err = lockFileContext(ctx, d.MutexPath(), syscall.LOCK_EX)
	if err != nil {
		return nil, nil, false, fmt.Errorf("could not lock %s: %w", d.MutexPath(), err)
	}
	held = checkHolders && OthersHold(d.UsersPath())
	users, err = lockFileContext(ctx, d.UsersPath(), syscall.LOCK_SH)
	if err != nil {
		return mu, nil, false, fmt.Errorf("could not lock %s: %w", d.UsersPath(), err)
	}
	return mu, users, held, nil
}

func (d SharedDaemon) ReadRecord() (string, error) {
	raw, err := paths.ReadRegularFile(d.State)
	return string(raw), err
}

// WriteRecord publishes the caller's fields under the start/stop mutex.
func (d SharedDaemon) WriteRecord(fields ...string) error {
	return paths.AtomicWrite(paths.WriteIn{Path: d.State, Data: []byte(strings.Join(fields, " ")), Mode: 0o600})
}

// ReleaseContext drops the users lock and marker even if the mutex wait fails.
// It runs last only with exclusive access to the users inode and either the
// mutex held or absent. A deleted profile's mutex must not be recreated.
func (d *SharedDaemon) ReleaseContext(ctx context.Context, endMarker, last func()) {
	f, err := paths.OpenLockedFileContext(ctx, d.MutexPath(), os.O_RDWR, syscall.LOCK_EX)
	if err == nil {
		defer f.Close()
	}
	fd := int(d.Users.Fd())
	paths.FlockFile(fd, syscall.LOCK_UN)
	if endMarker != nil {
		endMarker()
	}
	if (err == nil || errors.Is(err, os.ErrNotExist)) && paths.FlockFile(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		last()
	}
	d.Users.Close()
	d.Users = nil
}

// ArgvOf reads pid's argv with its argument boundaries from the kernel.
func ArgvOf(pid int) ([]string, bool) { return argvOf(pid) }

func boundedLockContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, paths.LockWait)
}

func lockFileContext(ctx context.Context, path string, how int) (*os.File, error) {
	return paths.OpenLockedFileContext(ctx, path, os.O_CREATE|os.O_RDWR, how)
}

// OthersHold is whether a session other than this one still holds the users
// lock. Call it under the mutex and before taking this session's own shared
// lock: flock is per open file, so our lock would answer yes. A lock file that
// cannot be read is held: doubt cannot justify stopping or replacing a daemon.
func OthersHold(path string) bool {
	f, err := paths.OpenLockedFile(path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return true
	}
	f.Close()
	return false
}

func SameFile(f *os.File, path string) bool {
	if f == nil || path == "" {
		return false
	}
	fi1, err1 := f.Stat()
	fi2, err2 := os.Stat(path)
	return err1 == nil && err2 == nil && os.SameFile(fi1, fi2)
}

// LockInstanceUsers takes an optional instance lock without recreating its directory.
func LockInstanceUsers(ctx context.Context, path string) *os.File {
	if path == "" {
		return nil
	}
	ctx, cancel := boundedLockContext(ctx)
	defer cancel()
	f, _ := lockFileContext(ctx, path, syscall.LOCK_SH)
	return f
}

const (
	routeHoldExitStdin = "--exit-on-stdin-eof"
	routeHoldSubagent  = "--subagent"
)

// Only a session's own hold names its profile for hop; subagent holds keep
// adapters alive without changing which profile the session reports.
type holdRole int

const (
	holdNone     holdRole = iota
	holdRoute             // a provider route's four-word hold
	holdSession           // a session's shared-adapter marker
	holdSubagent          // a shared adapter joined for a subagent pick
)

// routeHoldUsers proves the holder's identity from its executable and exact
// argv. Neither a reused PID nor a lookalike joined command line is proof.
func routeHoldUsers(pid int) (users string, role holdRole, ok bool) {
	if pid <= 0 {
		return "", holdNone, false
	}
	exe, argv, ok := ProcImage(pid)
	if !ok || len(argv) == 0 || !isLauncherComm(filepath.Base(exe)) ||
		!isLauncherComm(filepath.Base(argv[0])) {
		return "", holdNone, false
	}
	if len(argv) < 5 || argv[1] != "--internal" || argv[2] != "util" || argv[3] != "route-hold" {
		return "", holdNone, false
	}
	role = routeHoldRole(argv[5:])
	if role != holdNone {
		return argv[4], role, true
	}
	return "", holdNone, false
}

func routeHoldRole(flags []string) holdRole {
	switch {
	case len(flags) == 0:
		return holdRoute
	case len(flags) == 1 && flags[0] == routeHoldExitStdin:
		return holdSession
	case len(flags) == 2 && flags[0] == routeHoldExitStdin && flags[1] == routeHoldSubagent:
		return holdSubagent
	default:
		return holdNone
	}
}

func holdsRoute(pid int, users string) bool {
	if pid <= 0 || users == "" {
		return false
	}
	got, _, ok := routeHoldUsers(pid)
	return ok && got == users
}

// RouteHold takes the same shared lock as a session and acks it with "1".
// Routes hold until signaled; --exit-on-stdin-eof also exits when stdin closes.
func RouteHold(args []string, in io.Reader, out, errw io.Writer) int {
	return RouteHoldWithin(args, in, out, errw, paths.LockWait)
}

// RouteHoldWithin behaves like RouteHold with an explicit lock acquisition wait.
func RouteHoldWithin(args []string, in io.Reader, out, errw io.Writer, wait time.Duration) int {
	if len(args) == 0 || routeHoldRole(args[1:]) == holdNone {
		fmt.Fprintln(errw, "usage: ccmorph --internal util route-hold <users-file> ["+routeHoldExitStdin+" ["+routeHoldSubagent+"]]")
		return 2
	}
	watch := len(args) > 1
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	f, err := lockFileContext(ctx, args[0], syscall.LOCK_SH)
	if err != nil {
		return 1
	}
	defer f.Close()
	// Optional per-bridge holder lock (passed via env so argv stays identical
	// for #408/#1022 ownership checks).
	path := os.Getenv("CCMORPH_BRIDGE_HOLDERS")
	if ih := LockInstanceUsers(ctx, path); ih != nil {
		defer ih.Close()
	}
	if ctx.Err() != nil {
		return 1
	}
	cancel()
	c, stopSignals := proc.WatchTermSignals()
	defer stopSignals()
	fmt.Fprint(out, "1") // the hold has landed
	if !watch {
		<-c
		return 0
	}
	eof := make(chan struct{})
	if in == nil {
		<-c
		return 0
	}
	go func() {
		_, _ = io.Copy(io.Discard, in)
		close(eof)
	}()
	select {
	case <-c:
	case <-eof:
	}
	return 0
}

// EndRouteHold ends a route's hold without retiring the bridge. It waits for
// the holder to exit or its users lock to become free, even before reaping.
func EndRouteHold(holder, users string) {
	n, err := strconv.Atoi(holder)
	if err == nil {
		endHolder(n, users, true)
	}
}

func endHolder(pid int, users string, waitForUnlock bool) {
	if !holdsRoute(pid, users) {
		return
	}
	syscall.Kill(pid, syscall.SIGTERM)
	for range 200 { // ~2s
		if proc.Probe(pid) != proc.Alive || (waitForUnlock && !OthersHold(users)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
