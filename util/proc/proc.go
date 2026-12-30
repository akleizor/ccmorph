// Package proc owns process liveness probing (Probe, ProbeGroup), the shared
// termination signal set (TermSignals), process-group teardown (StopGroup,
// DrainGroup, WaitGroupGone), command isolation (IsolateCmd, IsolateGracefulCmd),
// and bounded commands (BoundedCmd, Run, RunOutput, RunCombinedOutput).
// It is a leaf (ADR 0001): domain, util, core, gateway, extensions, and cli all share it.
package proc

import (
	"context"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// TermSignals returns the four termination signals ccmorph catches so children
// and temporary state are cleaned up on terminal close, Ctrl-C, SIGTERM, or Ctrl-\.
func TermSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT}
}

// WatchTermSignals subscribes to termination signals until stop is called.
func WatchTermSignals() (sigs chan os.Signal, stop func()) {
	sigs = make(chan os.Signal, 4)
	signal.Notify(sigs, TermSignals()...)
	return sigs, func() { signal.Stop(sigs) }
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

// StartToken returns the kernel's start marker for pid, when available. A
// process's marker is stable for its lifetime and distinguishes PID reuse.
func StartToken(pid int) (string, bool) {
	if pid <= 0 || pid > math.MaxInt32 {
		return "", false
	}
	return startToken(pid)
}

// SignalIfSame attempts to signal pid only if it is signalable and its current
// start token matches started. It reports whether the signal was attempted.
func SignalIfSame(pid int, started string, sig syscall.Signal) bool {
	if pid <= 0 || pid > math.MaxInt32 || started == "" {
		return false
	}
	if Probe(pid) != Alive {
		return false
	}
	cur, ok := StartToken(pid)
	if !ok || cur != started {
		return false
	}
	_ = syscall.Kill(pid, sig)
	return true
}

// ParentAlive reports whether pid still names the watched parent. The PID must
// be signalable. If its start token is readable, a non-empty mismatch proves
// PID reuse; an unavailable token does not prove the parent is gone.
func ParentAlive(pid int, started string, readStart func(int) (string, bool)) bool {
	if Probe(pid) != Alive {
		return false
	}
	if started != "" && readStart != nil {
		current, ok := readStart(pid)
		return !ok || current == "" || current == started
	}
	return true
}

// WatchParent checks the parent immediately and at each interval, until stop
// closes or the parent is no longer alive. It calls onGone once on parent loss.
func WatchParent(pid int, started string, readStart func(int) (string, bool), interval time.Duration, stop <-chan struct{}, onGone func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ParentAlive(pid, started, readStart) {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
	onGone()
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

const defaultDrainWait = 250 * time.Millisecond

// DrainGroup kills any surviving members of process group pgid and polls until
// the group is gone or d elapses. A nonpositive d uses a 250 ms budget. An
// already-gone group returns immediately without signaling. Re-signaling on
// Alive catches descendants that were mid-fork during the first SIGKILL.
func DrainGroup(pgid int, d time.Duration) {
	if ProbeGroup(pgid) == Gone {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if d <= 0 {
		d = defaultDrainWait
	}
	for deadline := time.Now().Add(d); ; {
		switch ProbeGroup(pgid) {
		case Gone:
			return
		case Alive:
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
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

// IsolateCmd puts an already-constructed exec.Cmd in its own process group
// (Setpgid: true), killing the entire group on cancellation and capping
// post-exit output pipe drains at 500 ms so wedged descendants cannot hang waits.
func IsolateCmd(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd
}

// IsolateGracefulCmd puts an already-constructed exec.Cmd in its own process
// group (Setpgid: true), sending SIGTERM to the group on cancellation and
// giving the child up to grace via WaitDelay to stop its own helpers. Callers
// should follow Run/Output/CombinedOutput with DrainGroup to reap any
// surviving group descendants.
func IsolateGracefulCmd(cmd *exec.Cmd, grace time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = grace
}

// BoundedCmd builds an exec.Cmd bound to ctx and isolated via IsolateCmd.
func BoundedCmd(ctx context.Context, bin string, args ...string) *exec.Cmd {
	return IsolateCmd(exec.CommandContext(ctx, bin, args...))
}

// RunOutput runs bin with BoundedCmd, returns its stdout, and drains any
// surviving process-group descendants once the leader is reaped.
func RunOutput(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := BoundedCmd(ctx, bin, args...)
	out, err := cmd.Output()
	if cmd.Process != nil {
		DrainGroup(cmd.Process.Pid, 0)
	}
	return out, err
}

// RunCombinedOutput runs bin with BoundedCmd, returns merged stdout and stderr,
// and drains any surviving process-group descendants once the leader is reaped.
func RunCombinedOutput(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := BoundedCmd(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	if cmd.Process != nil {
		DrainGroup(cmd.Process.Pid, 0)
	}
	return out, err
}

// Run executes bin with BoundedCmd and drains any surviving process-group
// descendants once the leader is reaped.
func Run(ctx context.Context, bin string, args ...string) error {
	cmd := BoundedCmd(ctx, bin, args...)
	err := cmd.Run()
	if cmd.Process != nil {
		DrainGroup(cmd.Process.Pid, 0)
	}
	return err
}
