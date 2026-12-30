package quota

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

// refreshAuthDir holds its run in a new process group and catches TERM, INT,
// HUP and QUIT from before the temp dir exists: any of them — or the run's own
// timeout — ends the refresh by killing the group, draining the leader, and
// waiting for descendants to die before the scratch dir goes. The leader
// exiting is not the end of it: a helper it spawned stays in the group after
// the leader is reaped, and it must die too, or it outlives the temp dir its
// config lives in.

// fakeRefreshCLI puts a cliproxyapi stand-in first on PATH. It records the
// config path it was handed (naming the temp dir), its own pid, and the pid of
// a grandchild that ignores SIGTERM, and waits — so a leader that dies on
// SIGTERM leaves that grandchild behind unless the whole group is reaped.
// With CCM_REFRESH_IGN_TERM set the leader ignores SIGTERM too, exercising the
// grace-then-SIGKILL path.
func fakeRefreshCLI(t *testing.T, mark string, leaderIgnoresTerm bool) {
	t.Helper()
	const script = `#!/bin/sh
printf '%s' "$3" > "$CCM_REFRESH_MARK/conf"
printf '%s' "$$" > "$CCM_REFRESH_MARK/cpid"
sh -c 'trap "" TERM; sleep 300' &
printf '%s' "$!" > "$CCM_REFRESH_MARK/gpid"
if [ -n "$CCM_REFRESH_IGN_TERM" ]; then trap '' TERM; else trap 'exit 143' TERM; fi
wait
`
	bin := filepath.Join(mark, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CCM_REFRESH_MARK", mark)
	if leaderIgnoresTerm {
		t.Setenv("CCM_REFRESH_IGN_TERM", "1")
	}
	t.Cleanup(func() {
		for _, name := range []string{"cpid", "gpid"} {
			if pid, err := strconv.Atoi(strings.TrimSpace(readMark(t, mark, name))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
}

func readMark(t *testing.T, mark, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(mark, name))
	if err != nil {
		t.Fatalf("no %s recorded by the refresh stand-in: %v", name, err)
	}
	return string(b)
}

// waitMark waits until the stand-in has recorded name (it records the child
// and grandchild pids before it can be interrupted), so the test signals a
// refresh that is demonstrably running with its full tree alive.
func waitMark(t *testing.T, mark, name string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(mark, name)); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return strings.TrimSpace(string(b))
		}
		if time.Now().After(deadline) {
			t.Fatalf("refresh stand-in never recorded %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitGone(t *testing.T, what string, probe func() proc.State) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for probe() != proc.Gone {
		if time.Now().After(deadline) {
			t.Fatalf("%s still alive after the refresh ended", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// refreshTestDeadline lets the fixture expire only after its process tree is ready.
type refreshTestDeadline struct {
	context.Context
	expired chan struct{}
}

func (d refreshTestDeadline) Done() <-chan struct{} { return d.expired }

func (d refreshTestDeadline) Err() error {
	select {
	case <-d.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func runRefreshInterrupted(t *testing.T, sig syscall.Signal, leaderIgnoresTerm bool, want error) {
	t.Helper()
	mark := t.TempDir()
	fakeRefreshCLI(t, mark, leaderIgnoresTerm)

	ctx := t.Context()
	expired := make(chan struct{})
	if sig == 0 {
		ctx = refreshTestDeadline{Context: ctx, expired: expired}
	}

	errCh := make(chan error, 1)
	go func() { errCh <- refreshAuthDir(ctx, filepath.Join(mark, "auth", "codex")) }()
	conf := waitMark(t, mark, "conf")
	cpid, err := strconv.Atoi(waitMark(t, mark, "cpid"))
	if err != nil {
		t.Fatal(err)
	}
	gpid, err := strconv.Atoi(waitMark(t, mark, "gpid"))
	if err != nil {
		t.Fatal(err)
	}

	if sig == 0 {
		close(expired)
	} else if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, want) {
			t.Fatalf("refreshAuthDir = %v, want %v", err, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("refreshAuthDir did not return after %v", sig)
	}

	// The scratch dir and the whole process tree are gone by the time the
	// refresh returns: nothing downstream can observe a half-torn-down run.
	if fi, err := os.Stat(filepath.Dir(conf)); !os.IsNotExist(err) {
		t.Fatalf("refresh temp dir %v survived (stat: %v, mode %v)", filepath.Dir(conf), err, fi.Mode())
	}
	waitGone(t, "refresh child", func() proc.State { return proc.Probe(cpid) })
	waitGone(t, "refresh grandchild", func() proc.State { return proc.Probe(gpid) })
}

// The four termination signals reach the process the refresh runs in for real
// (kill(getpid(), …)), with a leader that dies on TERM and a grandchild that
// survives TERM — only the group SIGKILL clears it.
func TestRefreshInterruptedBySignalReapsTreeAndScratch(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(strings.TrimPrefix(sig.String(), "signal: "), func(t *testing.T) {
			runRefreshInterrupted(t, sig, false, context.Canceled)
		})
	}
}

// The timeout path: a refresh that ignores SIGTERM is SIGKILLed after the
// grace, leader and grandchild alike, and the temp dir still goes.
func TestRefreshTimeoutReapsIgnoringTreeAndScratch(t *testing.T) {
	runRefreshInterrupted(t, 0, true, context.DeadlineExceeded)
}

// A refresh that runs clean leaves no temp dir behind and reports success.
func TestRefreshSuccessRemovesScratch(t *testing.T) {
	mark := t.TempDir()
	bin := filepath.Join(mark, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "cliproxyapi"),
		[]byte("#!/bin/sh\nprintf '%s' \"$3\" > \"$CCM_REFRESH_MARK/conf\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CCM_REFRESH_MARK", mark)
	if err := refreshAuthDir(context.Background(), filepath.Join(mark, "auth", "codex")); err != nil {
		t.Fatalf("clean refresh = %v, want nil", err)
	}
	if fi, err := os.Stat(filepath.Dir(readMark(t, mark, "conf"))); !os.IsNotExist(err) {
		t.Fatalf("clean refresh left temp dir %v behind (stat: %v, mode %v)", filepath.Dir(readMark(t, mark, "conf")), err, fi.Mode())
	}
}
