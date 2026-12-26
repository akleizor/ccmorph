package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

var (
	prepareTimeout = 30 * time.Second
	prepareGrace   = 2 * time.Second
)

// prepare runs a profile's prepare_cmd before activation (`ccmorph use`) or
// session launch, so profiles backed by a local server or tunnel can bring
// their endpoint up before ccmorph probes it. It is bounded and owns the hook's
// process group: a hook that outlives prepareTimeout is killed rather than
// left running, and its timeout is a refusal rather than a hang. Stdout goes to
// stderr so a caller reading ccmorph's stdout (`use`, `-p`) never sees hook
// noise.
func (l *launcher) prepare(name, cmd string) bool {
	if cmd == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), prepareTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	c.Env = append(os.Environ(), "CCMORPH_PROFILE="+name)
	c.Stdin = os.Stdin
	c.Stdout = os.Stderr
	c.Stderr = os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if err := syscall.Kill(-c.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	c.WaitDelay = prepareGrace
	if err := c.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			l.err("prepare_cmd for '" + name + "' timed out after " + prepareTimeout.String() + ": " + cmd)
			fmt.Fprintf(os.Stderr, "  Fix or remove prepare_cmd in %s; run it by hand with: sh -c %s\n", l.conf(name), shellQuote(cmd))
			return false
		}
		l.err("prepare_cmd for '" + name + "' failed: " + err.Error())
		return false
	}
	return true
}
