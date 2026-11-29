package proc

import (
	"os"
	"os/exec"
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
	if os.Getuid() != 0 {
		if got := Probe(1); got != Unknown {
			t.Errorf("init as a non-root user: %v, want Unknown", got)
		}
	}
}
