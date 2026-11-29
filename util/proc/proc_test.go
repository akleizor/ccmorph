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
