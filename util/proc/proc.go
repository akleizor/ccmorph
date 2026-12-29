// Package proc answers whether a recorded pid is still a running process. It
// is a leaf (ADR 0001): adapter, shim, agentproxy, cli and util all ask it.
package proc

import (
	"math"
	"os"
	"syscall"
	"time"
)

// TermSignals returns the four termination signals ccmorph catches so children
// and temporary state are cleaned up on terminal close, Ctrl-C, SIGTERM, or Ctrl-\.
func TermSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT}
}

// State is what kill(pid, 0) can tell about a pid.
type State int

const (
	// Gone: no process holds the pid (ESRCH).
	Gone State = iota
	// Alive: a process this user may signal holds the pid.
	Alive
	// Unknown: a process holds the pid but cannot be signalled (EPERM), or
	// the probe failed some other way. Every process ccmorph starts is the
	// user's own, so this is either the pid reused by another user (the
	// recorded process is gone) or a sandbox refusing the signal (it may be
	// alive). Each caller decides which mistake it can afford: a process
	// watching its parent, or a reaper of disposable files, reads it as gone;
	// a check that would delete or tear down state a live session may still
	// use reads it as alive.
	Unknown
)

// Probe is kill(pid, 0) read as a State. A number no process can hold is
// Gone: kill(2) would read 0 and a negative pid as a process group, and the
// kernel would cut a pid past MaxInt32 down to some other process's.
func Probe(pid int) State {
	if pid <= 0 || pid > math.MaxInt32 {
		return Gone
	}
	return probeErr(syscall.Kill(pid, 0))
}

// ProbeGroup is kill(-pgid, 0) read as a State: whether any process still runs
// in process group pgid. Same bounds and error mapping as Probe.
func ProbeGroup(pgid int) State {
	if pgid <= 0 || pgid > math.MaxInt32 {
		return Gone
	}
	return probeErr(syscall.Kill(-pgid, 0))
}

func probeErr(err error) State {
	switch err {
	case nil:
		return Alive
	case syscall.ESRCH:
		return Gone
	default:
		return Unknown
	}
}

// WaitGroupGone polls ProbeGroup(pgid) every 50 ms until the group is Gone or d
// elapses. Invalid pgids report Gone immediately.
func WaitGroupGone(pgid int, d time.Duration) bool {
	if pgid <= 0 || pgid > math.MaxInt32 {
		return true
	}
	for deadline := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		if ProbeGroup(pgid) == Gone {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
}

// DrainGroup kills any surviving members of process group pgid once its leader
// has been reaped, and waits up to d for the group to empty when d > 0. Checking
// ProbeGroup first avoids signaling a recycled pid when the group is already gone.
func DrainGroup(pgid int, d time.Duration) {
	if ProbeGroup(pgid) == Gone {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if d > 0 {
		WaitGroupGone(pgid, d)
	}
}

// StopGroup tears down a Setpgid process group: SIGTERM the group, wait up to
// grace on exited (closed after cmd.Wait reaps the leader), escalate to SIGKILL
// if the leader ignores SIGTERM, then drain any surviving descendants for 1 s.
func StopGroup(pgid int, exited <-chan struct{}, grace time.Duration) {
	if pgid <= 0 || pgid > math.MaxInt32 {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-exited:
	case <-timer.C:
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-exited
	}
	DrainGroup(pgid, time.Second)
}
