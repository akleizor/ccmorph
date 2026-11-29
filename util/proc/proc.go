// Package proc answers whether a recorded pid is still a running process. It
// is a leaf (ADR 0001): adapter, shim, agentproxy, cli and util all ask it.
package proc

import "syscall"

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
	// alive). Each caller decides which mistake it can afford: a reaper or a
	// watcher of its own child reads it as gone; a check that would tear down
	// shared state another session uses reads it as alive.
	Unknown
)

// Probe is kill(pid, 0) read as a State. The pid is passed through as is:
// pid 0 and negative pids name process groups, so callers pass a recorded
// positive pid.
func Probe(pid int) State {
	switch err := syscall.Kill(pid, 0); err {
	case nil:
		return Alive
	case syscall.ESRCH:
		return Gone
	default:
		return Unknown
	}
}
