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
)

var (
	prepareTimeout = 30 * time.Second
	prepareGrace   = 2 * time.Second
)

// foregroundTerminal returns ccmorph's controlling terminal and its
// foreground group when ccmorph itself owns that foreground. A prepare hook
// keeps the caller's terminal stdin, so moving it into its own process group
// must also give that group the foreground while the hook runs; otherwise a
// terminal read would stop it with SIGTTIN. No terminal, or ccmorph running
// in the background, leaves the hook in its own group without touching the
// terminal.
func foregroundTerminal() (*os.File, int32) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, 0
	}
	fg, err := foregroundPgrp(int(tty.Fd()))
	if err != nil || int(fg) != syscall.Getpgrp() {
		tty.Close()
		return nil, 0
	}
	return tty, fg
}

// restoreForeground returns the terminal to the group that owned it before
// the hook ran. ccmorph is in the background while calling this, so SIGTTOU
// would stop it unless ignored for the ioctl; an explicit ignore by the
// caller is left as it was.
func restoreForeground(fd int, pgid int32) {
	reset := !signal.Ignored(syscall.SIGTTOU)
	if reset {
		signal.Ignore(syscall.SIGTTOU)
	}
	if err := setForegroundPgrp(fd, pgid); err == nil && reset {
		signal.Reset(syscall.SIGTTOU)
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
func (l *launcher) prepare(name, cmd string) bool {
	if cmd == "" {
		return true
	}
	tty, savedFG := foregroundTerminal()
	if tty != nil {
		fd := int(tty.Fd())
		defer func() {
			restoreForeground(fd, savedFG)
			tty.Close()
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), "CCMORPH_PROFILE="+name)
	c.Stdin = os.Stdin
	c.Stdout = os.Stderr
	c.Stderr = os.Stderr
	attr := &syscall.SysProcAttr{Setpgid: true}
	if tty != nil {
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
	if err := c.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			l.err("prepare_cmd for '" + name + "' timed out after " + prepareTimeout.String())
			fmt.Fprintf(os.Stderr, "  Fix or remove prepare_cmd in %s, then retry.\n", l.conf(name))
			return false
		}
		l.err("prepare_cmd for '" + name + "' failed: " + err.Error())
		return false
	}
	return true
}
