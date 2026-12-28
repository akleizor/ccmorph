package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/ui"
)

var (
	prepareTimeout = 30 * time.Second
	prepareGrace   = 2 * time.Second
)

// prepareContext returns the context that bounds prepare_cmd. Tests replace it
// to arm the deadline only after the hook writes its started marker, so shell
// startup cannot race the timeout (#1999).
var prepareContext = func(timeout time.Duration) (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithTimeoutCause(context.Background(), timeout, context.DeadlineExceeded)
	return ctx, func(error) { cancel() }
}

// openTerminal returns ccmorph's controlling terminal and whether ccmorph's
// group is its foreground now. A prepare hook keeps the caller's terminal
// stdin, so moving it into its own process group must also give that group
// the foreground while the hook runs; otherwise a terminal read would stop it
// with SIGTTIN. A job started in the background gets the handoff when the
// shell's `fg` brings ccmorph forward (see handOffTerminal).
func openTerminal() (*os.File, bool) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, false
	}
	fg, err := ui.ForegroundPgrp(int(tty.Fd()))
	return tty, err == nil && int(fg) == syscall.Getpgrp()
}

// setForegroundQuietly moves the terminal foreground from a group that may be
// in the background; SIGTTOU would stop ccmorph for the ioctl, so it is
// ignored meanwhile unless the caller already ignored it.
func setForegroundQuietly(fd int, pgid int32) {
	reset := !signal.Ignored(syscall.SIGTTOU)
	if reset {
		signal.Ignore(syscall.SIGTTOU)
	}
	if err := ui.SetForegroundPgrp(fd, pgid); err == nil && reset {
		signal.Reset(syscall.SIGTTOU)
	}
}

// handOffTerminal waits for ccmorph's group to become the terminal foreground
// (the shell's `fg` on a job that began in the background) and then gives the
// foreground to the hook's group and continues it, so a hook stopped by
// SIGTTIN reads its line as it did before grouping. It stops when done closes.
func handOffTerminal(fd int, hook int32, done <-chan struct{}) {
	t := time.NewTicker(25 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			if fg, err := ui.ForegroundPgrp(fd); err == nil && int(fg) == syscall.Getpgrp() {
				setForegroundQuietly(fd, hook)
				syscall.Kill(-int(hook), syscall.SIGCONT)
				return
			}
		}
	}
}

// prepare runs a profile's prepare_cmd before activation (`ccmorph use`) or
// session launch, so profiles backed by a local server or tunnel can bring
// their endpoint up before ccmorph probes it. It is bounded and owns the hook's
// process group: a hook that outlives prepareTimeout is killed rather than
// left running, and its timeout is a refusal rather than a hang. A hook with
// ccmorph's terminal gets the foreground group while it runs, so terminal
// input works as it did before grouping; stdout goes to stderr so a caller
// reading ccmorph's stdout (`use`, `-p`) never sees hook noise. Refusals name
// the profile and repair file without echoing the hook body, which may hold
// credentials.
func prepare(flow *runtimeEnv, name, cmd string) bool {
	if cmd == "" {
		return true
	}
	tty, inFG := openTerminal()
	ctx, cancel := prepareContext(prepareTimeout)
	defer cancel(context.Canceled)
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), "CCMORPH_PROFILE="+name)
	c.Stdin = os.Stdin
	c.Stdout = os.Stderr
	c.Stderr = os.Stderr
	attr := &syscall.SysProcAttr{Setpgid: true}
	if tty != nil && inFG {
		attr.Foreground = true
		attr.Ctty = int(tty.Fd())
	}
	c.SysProcAttr = attr
	c.Cancel = func() error {
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	c.WaitDelay = prepareGrace
	err := c.Start()
	if err == nil {
		done := make(chan struct{})
		handed := make(chan struct{})
		hook := int32(c.Process.Pid)
		if tty != nil {
			fd := int(tty.Fd())
			if !inFG {
				go func() {
					defer close(handed)
					handOffTerminal(fd, hook, done)
				}()
			} else {
				close(handed)
			}
			defer func() {
				close(done)
				<-handed
				// Give the terminal back if the hook's group still holds it.
				if fg, e := ui.ForegroundPgrp(fd); e == nil && fg == hook {
					setForegroundQuietly(fd, int32(syscall.Getpgrp()))
				}
				tty.Close()
			}()
		}
		err = c.Wait()
	} else if tty != nil {
		tty.Close()
	}
	if err != nil {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			flow.err("prepare_cmd for '" + name + "' timed out after " + prepareTimeout.String())
			fmt.Fprintf(os.Stderr, "  Fix or remove prepare_cmd in %s, then retry.\n", flow.conf(name))
			return false
		}
		flow.err("prepare_cmd for '" + name + "' failed: " + err.Error())
		return false
	}
	return true
}
