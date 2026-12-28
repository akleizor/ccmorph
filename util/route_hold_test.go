package util

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func waitGone(pid int, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		var ws syscall.WaitStatus
		_, _ = syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
		if proc.Probe(pid) != proc.Alive {
			return true
		}
	}
	return false
}

// TestMain lets a test run this binary as a route hold: with
// CCMORPH_TEST_HOLD_USERS set it takes routeHold's hold on that file, whatever
// its argv says, and runs no test; started as the core's own
// `<core> util route-hold <users> …` it runs util's route-hold with its real
// argv, which is the shape a session's shared-adapter marker takes (#1022).
// It is also the fake security the keychain tests put on PATH under the name
// "security" (GH-830): that dispatch needs both variables, so an operator's env
// alone runs no test differently.
func TestMain(m *testing.M) {
	if state := os.Getenv(fakeSecurityEnv); state != "" && filepath.Base(os.Args[0]) == "security" {
		os.Exit(fakeSecurity(state, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if users := os.Getenv("CCMORPH_TEST_HOLD_USERS"); users != "" {
		os.Exit(routeHold([]string{users}, nil, os.Stdout, io.Discard))
	}
	if len(os.Args) > 2 && os.Args[1] == "util" && os.Args[2] == "route-hold" {
		os.Exit(routeHold(os.Args[3:], os.Stdin, os.Stdout, os.Stderr))
	}
	// Resolve bundled manifests exactly as an installed binary does.
	lib, err := filepath.Abs("../lib")
	if err != nil {
		panic(err)
	}
	os.Setenv("CCMORPH_LIB_DIR", lib)
	code := m.Run()
	os.Exit(code)
}

// coreCopy is this test binary under the name ccmorph-core: a hard link, or a
// copy where the temp dir is on another volume. Never a symlink: darwin names a
// process after the file a symlink resolves to, so a linked holder would read
// as util.test, never as the core (#408).
func coreCopy(t *testing.T) string {
	t.Helper()
	core := filepath.Join(t.TempDir(), "ccmorph-core")
	if os.Link(os.Args[0], core) == nil {
		return core
	}
	src, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	dst, err := os.OpenFile(core, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	return core
}

// defaultTestTimeout is go test's own default -timeout: the bound a run that set none still has.
const defaultTestTimeout = 10 * time.Minute

// holdWaitDeadline is when a holder that has not answered is called stuck: half of what the test
// binary's own -timeout has left (end; defaultTestTimeout from now when it has none). The only bound
// a holder cannot outgrow and the helper does not invent: a starved start or a delayed lock gets the
// whole budget, a stuck holder fails with a verdict before the suite's panic (#998).
func holdWaitDeadline(now, end time.Time, hasEnd bool) time.Time {
	if !hasEnd {
		end = now.Add(defaultTestTimeout)
	}
	return now.Add(end.Sub(now) / 2)
}

// awaitHold reads the holder's one byte from pr until deadline: nil only for "1".
func awaitHold(pr *os.File, deadline time.Time) error {
	if err := pr.SetReadDeadline(deadline); err != nil {
		return err
	}
	one := make([]byte, 1)
	if _, err := io.ReadFull(pr, one); err != nil {
		return err
	}
	if one[0] != '1' {
		return fmt.Errorf("the holder answered %q, want \"1\"", one)
	}
	return nil
}

// holdProc runs this test binary from the file exe with argv as its whole argv,
// holding users (TestMain), and returns once the hold has landed.
//
// The wait carries no literal: a start the scheduler starved and a lock delayed
// behind a stalled disk are the machine's, never evidence that the hold failed
// (#935), and a start sample predicts nothing about the delay after it. The
// only bound is one the helper does not invent — the test binary's own
// -timeout, half of what it has left (holdWaitDeadline) — so a holder that
// gets the whole budget still lands, while one that never answers ends the
// test with a verdict before the suite's own panic (#998, #874's rule: bounds
// from conditions, not literals).
func holdProc(t *testing.T, exe, users string, argv ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(exe)
	cmd.Args = argv
	cmd.Env = append(os.Environ(), "CCMORPH_TEST_HOLD_USERS="+users)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	go cmd.Wait()
	t.Cleanup(func() { cmd.Process.Kill() })
	defer pr.Close()
	end, hasEnd := t.Deadline()
	if err := awaitHold(pr, holdWaitDeadline(time.Now(), end, hasEnd)); err != nil {
		t.Fatalf("the hold never landed: %v", err)
	}
	return cmd
}

// TestHoldWaitDeadline pins the wait's only bound: half of what the test
// binary's own -timeout has left, Go's default when the run set none, and a
// verdict at once for an end already passed (#998).
func TestHoldWaitDeadline(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		end     time.Time
		hasEnd  bool
		want    time.Time
		notLate bool // an end already passed must never push the wait past now
	}{
		{"half of what the run has left", now.Add(600 * time.Second), true, now.Add(300 * time.Second), false},
		{"Go's own default when the run set none", time.Time{}, false, now.Add(5 * time.Minute), false},
		{"an end already passed ends the wait at once", now.Add(-2 * time.Second), true, now.Add(-time.Second), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := holdWaitDeadline(now, c.end, c.hasEnd)
			if !got.Equal(c.want) {
				t.Fatalf("deadline %v, want %v", got, c.want)
			}
			if c.notLate && got.After(now) {
				t.Fatalf("deadline %v is after now; a passed end must end the wait at once", got)
			}
		})
	}
}

// TestAwaitHold pins the read the holder's answer comes through: a deadline
// that ends a silent holder with ErrDeadlineExceeded (never an unbounded
// wait), a late "1" that is still accepted, EOF when the writer is gone, and
// a wrong byte that is not an answer (#998).
func TestAwaitHold(t *testing.T) {
	t.Parallel()
	t.Run("a silent holder is ended by the deadline", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pr.Close(); pw.Close() })
		if err := awaitHold(pr, time.Now().Add(100*time.Millisecond)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("got %v, want the deadline to end a holder that never answers", err)
		}
	})
	t.Run("a late answer is not a failure", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pr.Close(); pw.Close() })
		go func() {
			time.Sleep(300 * time.Millisecond)
			pw.WriteString("1")
		}()
		if err := awaitHold(pr, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("a holder that answers late must land: %v", err)
		}
	})
	t.Run("a closed writer is EOF", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pr.Close() })
		pw.Close()
		if err := awaitHold(pr, time.Now().Add(time.Hour)); !errors.Is(err, io.EOF) {
			t.Fatalf("got %v, want EOF from a writer that closed without an answer", err)
		}
	})
	t.Run("a wrong byte is not an answer", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pr.Close(); pw.Close() })
		pw.WriteString("0")
		if err := awaitHold(pr, time.Now().Add(time.Hour)); err == nil {
			t.Fatal("a holder that answered \"0\" must not read as a landed hold")
		}
	})
}

// TestHoldProcWaitsOutAHolderThatLocksLate is the reviewer's pause-before-flock
// case: a healthy holder delayed after it started must still land. The users
// file is held exclusively for a second, so the child's shared lock cannot be
// taken before the release; the assertion is causal — holdProc returned only
// once the release had happened — never a wall-clock bound (#998).
func TestHoldProcWaitsOutAHolderThatLocksLate(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), ".p.bridge.users")
	f, err := LockFile(users, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(time.Second)
		close(released)
		f.Close()
	}()
	holdProc(t, os.Args[0], users, "argv0")
	select {
	case <-released:
	default:
		t.Fatal("the hold landed while the exclusive lock was held")
	}
}

// argvOf keeps the argument boundaries the joined command line loses: one
// argument holding spaces is one element (#408). The process it reads stays
// running until it is read (holdProc), because a process that exits on its own
// arguments has no command line left to read on Linux.
func TestArgvOfKeepsArgumentBoundaries(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), ".p.bridge.users")
	p := holdProc(t, os.Args[0], users, "argv0", "60", "a b", "c")
	argv, ok := argvOf(p.Process.Pid)
	if !ok || len(argv) != 4 || argv[0] != "argv0" || argv[1] != "60" || argv[2] != "a b" || argv[3] != "c" {
		t.Fatalf("argv must read one element per argument, got %q %v", argv, ok)
	}
}

// endHold signals a holder PID only while the process table shows the core's
// route hold on the users file, proven by the executable (comm ccmorph-core)
// and the exact operands: a number the system reused, or a program whose argv
// carries the same words, may be another session's process, whose hold — and
// the bridge that hold keeps alive — would end with it (#408).
func TestEndRouteHoldSignalsOnlyTheRouteHold(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), ".p.bridge.users")
	t.Run("a PID the system reused", func(t *testing.T) {
		t.Parallel()
		other := exec.Command("sleep", "60")
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		go other.Wait()
		t.Cleanup(func() { other.Process.Kill() })
		EndRouteHold(strconv.Itoa(other.Process.Pid), users)
		// A signalled sleep turns zombie until reaped, and Kill alone reads a
		// zombie as alive, so the check must reap: waitGone polls Wait4.
		if waitGone(other.Process.Pid, 1e9) {
			t.Fatal("endHold must never signal a PID that does not run the route's hold")
		}
	})
	core, self := coreCopy(t), os.Args[0]
	survives := func(name string, start func(t *testing.T) *exec.Cmd) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := start(t)
			EndRouteHold(strconv.Itoa(p.Process.Pid), users)
			if waitGone(p.Process.Pid, 1e9) {
				t.Fatal("endHold must never signal a process that is not the route's own hold")
			}
		})
	}
	survives("another program with the words in one argument", func(t *testing.T) *exec.Cmd {
		return holdProc(t, self, users, self, "-c", "import time; time.sleep(60)", "util route-hold "+users)
	})
	survives("another program under the name ccmorph-core", func(t *testing.T) *exec.Cmd {
		return holdProc(t, self, users, core, "util", "route-hold", users)
	})
	survives("ccmorph-core holding another users file", func(t *testing.T) *exec.Cmd {
		return holdProc(t, core, users+"x", core, "util", "route-hold", users+"x")
	})
	survives("ccmorph-core with an extra operand", func(t *testing.T) *exec.Cmd {
		return holdProc(t, core, users, core, "util", "route-hold", users, "more")
	})
	// The joined command line cannot tell this one operand from the words it
	// spells: the process holds another file whose name ends the way a route's
	// argv does.
	survives("ccmorph-core holding a file named like the route's argv", func(t *testing.T) *exec.Cmd {
		other := t.TempDir() + "/ccmorph-core util route-hold " + users
		if err := os.MkdirAll(filepath.Dir(other), 0o700); err != nil {
			t.Fatal(err)
		}
		return holdProc(t, core, other, core, "util", "route-hold", other)
	})
	t.Run("the route's own holder", func(t *testing.T) {
		t.Parallel()
		h := holdProc(t, core, users, core, "util", "route-hold", users)
		EndRouteHold(strconv.Itoa(h.Process.Pid), users)
		if !waitGone(h.Process.Pid, 3e9) {
			t.Fatal("the route's own holder must still be ended")
		}
	})
}

// TestRouteHoldFlag runs the real verb through a core-named copy of this test
// binary, with CCMORPH_TEST_HOLD_USERS emptied so TestMain takes the argv
// dispatch: the readiness byte comes before any watch, EOF ends a flagged hold,
// the unflagged form ignores stdin and still ends on SIGTERM, and a bad or extra
// operand is a usage error (#1022).
func TestRouteHoldFlag(t *testing.T) {
	t.Parallel()
	core := coreCopy(t)
	users := filepath.Join(t.TempDir(), ".gw.bridge.users")

	// start runs the real verb as a child and hands back its stdout and the
	// result of its Wait; cleanup kills a child a failed subtest left behind.
	start := func(t *testing.T, stdin io.Reader, args ...string) (*exec.Cmd, io.Reader, <-chan error) {
		t.Helper()
		cmd := exec.Command(core, append([]string{"util", "route-hold"}, args...)...)
		cmd.Env = append(os.Environ(), "CCMORPH_TEST_HOLD_USERS=")
		cmd.Stdin = stdin
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				<-done
			}
		})
		return cmd, stdout, done
	}
	readiness := func(t *testing.T, stdout io.Reader) {
		t.Helper()
		one := make([]byte, 1)
		if _, err := io.ReadFull(stdout, one); err != nil || one[0] != '1' {
			t.Fatalf("the hold must print its readiness byte first: %v %q", err, one)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"a flagged hold ends on stdin EOF", []string{users, routeHoldExitStdin}},
		{"a subagent's flagged hold ends on stdin EOF", []string{users, routeHoldExitStdin, routeHoldSubagent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd, stdout, done := start(t, pr, tc.args...)
			pr.Close() // the child holds its own read end
			readiness(t, stdout)
			if syscall.Kill(cmd.Process.Pid, 0) != nil {
				t.Fatal("the hold must stay up while its stdin is open")
			}
			pw.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("a hold whose stdin reached EOF must exit 0: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the hold did not end when its stdin reached EOF")
			}
		})
	}
	t.Run("usage", func(t *testing.T) {
		for _, args := range [][]string{
			{users, "--bogus"},
			{users, "a", "b"},
			{users, routeHoldExitStdin, "--bogus"},
		} {
			cmd := exec.Command(core, append([]string{"util", "route-hold"}, args...)...)
			cmd.Env = append(os.Environ(), "CCMORPH_TEST_HOLD_USERS=")
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 {
				t.Errorf("%v: exit %v, want 2", args, err)
			}
			if !strings.Contains(stderr.String(), "usage: ccmorph-core util route-hold") {
				t.Errorf("%v: stderr %q, want the usage line", args, stderr.String())
			}
		}
	})
	t.Run("an unflagged hold ignores stdin and ends on SIGTERM", func(t *testing.T) {
		devnull, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer devnull.Close()
		cmd, stdout, done := start(t, devnull, users)
		readiness(t, stdout)
		// EOF has long been read; only a process still running can be signalled.
		time.Sleep(300 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("the unflagged hold must survive stdin EOF, exited %v", err)
		default:
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("a signalled hold must exit 0: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the hold did not end on SIGTERM")
		}
	})
}
