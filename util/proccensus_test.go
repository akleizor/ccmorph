package util

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestProcCensusSeesThisTree pins what the rc-hosts supervisor owns a parked
// session's tree with (#1128): the census names this process under its parent
// and the child it started under this process, each carrying exactly the mark
// ProcStartToken answers for it — so a token recorded from one read is
// re-checkable against the next, which is the whole basis for signalling a
// pid the census says is still the same process.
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
