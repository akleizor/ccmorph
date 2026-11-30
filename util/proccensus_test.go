package util

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// TestProcCensusSeesThisTree checks this process and its child's parentage and
// verifies that both start marks match ProcStartToken.
func TestProcCensusSeesThisTree(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Skipf("cannot start a child here: %v", err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()

	rows, ok := ProcCensus()
	if !ok || len(rows) == 0 {
		t.Fatal("the census must be readable wherever the process table is")
	}
	byPid := map[int]CensusRow{}
	for _, r := range rows {
		byPid[r.PID] = r
	}
	mine, ok := byPid[os.Getpid()]
	if !ok || mine.PPID != os.Getppid() {
		t.Fatalf("this process must sit under its parent, got %+v", mine)
	}
	if tok, ok := ProcStartToken(os.Getpid()); !ok || mine.Start != tok {
		t.Fatalf("a census row must carry ProcStartToken's own mark: census %q, token %q", mine.Start, tok)
	}
	c, ok := byPid[child.Process.Pid]
	if !ok || c.PPID != os.Getpid() || c.Zombie {
		t.Fatalf("the child must be listed under this process, alive, got %+v", c)
	}
	if tok, ok := ProcStartToken(child.Process.Pid); !ok || c.Start != tok {
		t.Fatalf("the child's census mark must match its token: census %q, token %q", c.Start, tok)
	}
}

// TestProcCensusFlagsAZombie: a process that exited and waits to be reaped is
// no longer running anything, and a tree walker must not spend a SIGKILL on it
// or wait for it to die. The row stays in the census (its pid is still held)
// and the zombie flag is the whole answer.
func TestProcCensusFlagsAZombie(t *testing.T) {
	child := exec.Command("/bin/sleep", "0")
	if err := child.Start(); err != nil {
		t.Skipf("cannot start a child here: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	seen := false
	for !seen && time.Now().Before(deadline) {
		if rows, ok := ProcCensus(); ok {
			for _, r := range rows {
				if r.PID == child.Process.Pid && r.Zombie {
					seen = true
				}
			}
		}
		if !seen {
			time.Sleep(50 * time.Millisecond)
		}
	}
	child.Wait() // reap so a passing child is not left held past the test
	if !seen {
		t.Fatalf("the exited child (pid %d) must read as a zombie in the census until it is reaped",
			child.Process.Pid)
	}
}

func TestProcCensusFlagsAStoppedChild(t *testing.T) {
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { child.Process.Kill(); child.Wait() }()
	row := func() (CensusRow, bool) {
		rows, _ := ProcCensus()
		for _, r := range rows {
			if r.PID == child.Process.Pid {
				return r, true
			}
		}
		return CensusRow{}, false
	}
	if r, ok := row(); !ok || r.Stopped {
		t.Fatalf("expected a live running child, got %+v", r)
	}
	if err := child.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if r, ok := row(); ok && r.Stopped && !r.Zombie {
			return
		}
	}
	t.Fatal("census did not report the stopped child")
}
