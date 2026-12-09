// Package proc answers whether a recorded pid is still a running process. It
// is a leaf (ADR 0001): adapter, shim, agentproxy, cli and util all ask it.
package proc

import (
	"math"
	"syscall"
)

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
