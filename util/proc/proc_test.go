package proc

import (
	"math"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestProbeTellsTheThreeAnswersApart(t *testing.T) {
	if got := Probe(os.Getpid()); got != Alive {
		t.Errorf("own pid: %v, want Alive", got)
	}
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if got := Probe(cmd.Process.Pid); got != Gone {
		t.Errorf("reaped child: %v, want Gone", got)
	}
	// pid 1 is another user's only where this runner says so: in a container
	// whose init is the test user, kill(1, 0) succeeds and there is no EPERM.
	if syscall.Kill(1, 0) == syscall.EPERM {
		if got := Probe(1); got != Unknown {
			t.Errorf("another user's init: %v, want Unknown", got)
		}
	}
	for _, pid := range []int{0, -1, -os.Getpid(), math.MaxInt32 + 1 + os.Getpid()} {
		if got := Probe(pid); got != Gone {
			t.Errorf("pid %d names no process: %v, want Gone", pid, got)
		}
	}
}

func TestProbeGroupTellsAliveGoneAndInvalidApart(t *testing.T) {
	if got := ProbeGroup(syscall.Getpgrp()); got != Alive {
		t.Errorf("own pgrp: %v, want Alive", got)
	}

	cmd := exec.Command("cat")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	if got := ProbeGroup(pgid); got != Alive {
		t.Errorf("live child pgrp %d: %v, want Alive", pgid, got)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := ProbeGroup(pgid); got != Gone {
		t.Errorf("reaped child pgrp %d: %v, want Gone", pgid, got)
	}

	for _, invalid := range []int{0, -1, -syscall.Getpgrp(), math.MaxInt32 + 1} {
		if got := ProbeGroup(invalid); got != Gone {
			t.Errorf("invalid pgid %d: %v, want Gone", invalid, got)
		}
	}
}

func TestProbeErrMapsSyscallErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want State
	}{
		{"nil", nil, Alive},
		{"ESRCH", syscall.ESRCH, Gone},
		{"EPERM", syscall.EPERM, Unknown},
		{"EINVAL", syscall.EINVAL, Unknown},
	} {
		if got := probeErr(tc.err); got != tc.want {
			t.Errorf("probeErr(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
