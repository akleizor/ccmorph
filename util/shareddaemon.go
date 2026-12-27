package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

// sharedDaemon is the record basename and the users lock for one acquisition.
// The bridge and adapter supply their own record fields and stop policy.
type sharedDaemon struct {
	state string
	users *os.File
}

func (d sharedDaemon) mutexPath() string { return d.state + ".lock" }
func (d sharedDaemon) usersPath() string { return d.state + ".users" }

// acquire takes the mutex first, then the users lock. The caller closes any
// returned mutex, even if the users lock fails. A bridge samples existing
// holders before taking its own shared lock.
func (d sharedDaemon) acquire(checkHolders bool) (mu, users *os.File, held bool, err error) {
	mu, err = lockFile(d.mutexPath(), syscall.LOCK_EX)
	if err != nil {
		return nil, nil, false, fmt.Errorf("could not lock %s: %w", d.mutexPath(), err)
	}
	held = checkHolders && othersHold(d.usersPath())
	users, err = lockFile(d.usersPath(), syscall.LOCK_SH)
	if err != nil {
		return mu, nil, false, fmt.Errorf("could not lock %s: %w", d.usersPath(), err)
	}
	return mu, users, held, nil
}

func (d sharedDaemon) readRecord() (string, error) {
	raw, err := os.ReadFile(d.state)
	return string(raw), err
}

// writeRecord publishes the caller's fields under the start/stop mutex.
func (d sharedDaemon) writeRecord(fields ...string) error {
	return os.WriteFile(d.state, []byte(strings.Join(fields, " ")), 0o600)
}

// release ends the users lock, drops any session marker, then runs last only
// with exclusive access to the same users inode. A deleted profile's mutex
// must not be recreated, but its old daemon can still be stopped.
func (d *sharedDaemon) release(endMarker, last func()) {
	if f, err := os.OpenFile(d.mutexPath(), os.O_RDWR, 0); err == nil {
		flockFile(int(f.Fd()), syscall.LOCK_EX)
		defer f.Close()
	}
	fd := int(d.users.Fd())
	flockFile(fd, syscall.LOCK_UN)
	if endMarker != nil {
		endMarker()
	}
	if flockFile(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		last()
	}
	d.users.Close()
	d.users = nil
}

// ownedDaemon distinguishes a non-owner or dead PID from an unreadable PID
// that might still own the daemon.
func ownedDaemon(pid int, match func([]string) bool) (yours, known bool) {
	if pid <= 0 {
		return false, true
	}
	if argv, ok := argvOfPID(pid); ok {
		return match(argv), true
	}
	return false, proc.Probe(pid) == proc.Gone
}

func lockFile(path string, how int) (*os.File, error) {
	return openLockedFile(path, os.O_CREATE|os.O_RDWR, how)
}

func openLockedFile(path string, flags, how int) (*os.File, error) {
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	if err := flockFile(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// flockSyscall is syscall.Flock; tests swap it to inject an interrupted call.
var flockSyscall = syscall.Flock

// flockFile takes how on fd, retrying when the kernel interrupts the call.
// EINTR can come from async preemption and is not an answer about the lock:
// treating it as contention makes a free lock read as held.
func flockFile(fd, how int) error {
	for {
		err := flockSyscall(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// othersHold is whether a session other than this one still holds the users
// lock. Call it under the mutex and before taking this session's own shared
// lock: flock is per open file, so our lock would answer yes. A lock file that
// cannot be read is held: doubt cannot justify stopping or replacing a daemon.
func othersHold(path string) bool {
	f, err := lockFile(path, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return true
	}
	f.Close()
	return false
}

func sameFile(f *os.File, path string) bool {
	if f == nil || path == "" {
		return false
	}
	fi1, err1 := f.Stat()
	fi2, err2 := os.Stat(path)
	return err1 == nil && err2 == nil && os.SameFile(fi1, fi2)
}

// argvOfPID reads the argv the ownership checks use; a test swaps in a reader
// that cannot answer for a pid, as an unreadable table or a row without argv
// does.
var argvOfPID = argvOf

func lockInstanceUsers(dir, path string) *os.File {
	if path == "" {
		return nil
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return nil
	}
	f, _ := lockFile(path, syscall.LOCK_SH)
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
	switch {
	case len(argv) == 4 && argv[1] == "util" && argv[2] == "route-hold":
		return argv[3], holdRoute, true
	case len(argv) == 5 && argv[1] == "util" && argv[2] == "route-hold" && argv[4] == routeHoldExitStdin:
		return argv[3], holdSession, true
	case len(argv) == 6 && argv[1] == "util" && argv[2] == "route-hold" && argv[4] == routeHoldExitStdin && argv[5] == routeHoldSubagent:
		return argv[3], holdSubagent, true
	}
	return "", holdNone, false
}

func holdsRoute(pid int, users string) bool {
	if pid <= 0 || users == "" {
		return false
	}
	got, _, ok := routeHoldUsers(pid)
	return ok && got == users
}

// sessionHold keeps the write end of a pipe so a route-hold exits when its
// launcher releases the pipe or dies.
type sessionHold struct {
	pid int
	in  *os.File
}

const sessionHoldReady = 10 * time.Second

// startSessionHold waits for the child to acknowledge its shared users lock.
func startSessionHold(core, users string, role holdRole) (*sessionHold, bool) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, false
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, false
	}
	argv := []string{"util", "route-hold", users, routeHoldExitStdin}
	if role == holdSubagent {
		argv = append(argv, routeHoldSubagent)
	}
	cmd := exec.Command(core, argv...)
	cmd.Stdin, cmd.Stdout = inR, readyW
	// Its own session: a terminal signal to the launch's group must not end a
	// hold whose launch keeps running.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		inR.Close()
		inW.Close()
		readyR.Close()
		readyW.Close()
		return nil, false
	}
	inR.Close()
	readyW.Close()
	go cmd.Wait() // reap it; the pipe says when it goes
	readyR.SetReadDeadline(time.Now().Add(sessionHoldReady))
	one := make([]byte, 1)
	_, err = io.ReadFull(readyR, one)
	readyR.Close()
	if err != nil || one[0] != '1' {
		inW.Close()
		cmd.Process.Kill()
		return nil, false
	}
	return &sessionHold{pid: cmd.Process.Pid, in: inW}, true
}

// routeHold takes the same shared lock as a session and acks it with "1".
// Routes hold until signaled; adapter markers also exit when stdin closes.
func routeHold(args []string, in io.Reader, out, errw io.Writer) int {
	watch := false
	switch {
	case len(args) == 2 && args[1] == routeHoldExitStdin:
		watch = true
	case len(args) == 3 && args[1] == routeHoldExitStdin && args[2] == routeHoldSubagent:
		watch = true
	case len(args) == 1:
	default:
		fmt.Fprintln(errw, "usage: ccmorph-core util route-hold <users-file> ["+routeHoldExitStdin+" ["+routeHoldSubagent+"]]")
		return 2
	}
	f, err := lockFile(args[0], syscall.LOCK_SH)
	if err != nil {
		return 1
	}
	defer f.Close()
	// Optional per-bridge holder lock (passed via env so argv stays identical
	// for #408/#1022 ownership checks).
	path := os.Getenv("CCMORPH_BRIDGE_HOLDERS")
	if ih := lockInstanceUsers(filepath.Dir(path), path); ih != nil {
		defer ih.Close()
	}
	fmt.Fprint(out, "1") // the hold has landed
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM, syscall.SIGINT)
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

// Session markers watch only their PID; probing the users lock could recreate
// a file after the profile was removed.
func endSessionHold(holder int, users string) {
	endHolder(holder, users, false)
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
		if proc.Probe(pid) != proc.Alive || (waitForUnlock && !othersHold(users)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
