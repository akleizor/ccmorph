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

	"github.com/akleizor/ccmorph/util/paths"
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

// TestMain runs this binary as a route hold when CCMORPH_TEST_HOLD_USERS is set, as
// the core's own `<core> util route-hold <users> …` when argv says so — the shape a
// session's shared-adapter marker takes (#1022) — and as the keychain tests' fake
// "security" on PATH (GH-830); either variable alone runs no test differently.
func TestMain(m *testing.M) {
	if users := os.Getenv("CCMORPH_TEST_HOLD_USERS"); users != "" {
		os.Exit(RouteHold([]string{users}, nil, os.Stdout, io.Discard))
	}
	if len(os.Args) > 3 && os.Args[1] == "--internal" && os.Args[2] == "util" && os.Args[3] == "route-hold" {
		os.Exit(RouteHold(os.Args[4:], os.Stdin, os.Stdout, os.Stderr))
	}
	lib, err := filepath.Abs("../lib") // resolve bundled manifests as an installed binary does
	if err != nil {
		panic(err)
	}
	os.Setenv("CCMORPH_LIB_DIR", lib)
	os.Exit(m.Run())
}

// coreCopy is this test binary under the name ccmorph: a hard link, or a copy
// where the temp dir is on another volume. Never a symlink: darwin names a process
// after the file a symlink resolves to, never as ccmorph (#408).
func coreCopy(t *testing.T) string {
	t.Helper()
	core := filepath.Join(t.TempDir(), "ccmorph")
	if os.Link(os.Args[0], core) == nil {
		return core
	}
	src, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(core, src, 0o755); err != nil {
		t.Fatal(err)
	}
	return core
}

// defaultTestTimeout is go test's own default -timeout: the bound a run that set none still has.
const defaultTestTimeout = 10 * time.Minute

// holdWaitDeadline is when a holder that has not answered is called stuck: half of what
// the test binary's own -timeout has left (defaultTestTimeout from now when it has none)
// — the only bound a holder cannot outgrow and the helper does not invent (#998).
func holdWaitDeadline(now, end time.Time, hasEnd bool) time.Time {
	if !hasEnd {
		end = now.Add(defaultTestTimeout)
	}
	return now.Add(end.Sub(now) / 2)
}

// awaitHold reads the holder's one byte from pr until deadline: nil only for "1". A
// deadline that ends a silent holder beats an unbounded wait; a late "1" still lands;
// a closed writer is EOF; a wrong byte is not an answer (#998).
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

// holdProc runs this test binary from the file exe with argv as its whole argv, holding
// users (TestMain), and returns once the hold has landed. The wait carries no literal —
// a starved start and a lock delayed behind a stalled disk are the machine's, never
// evidence (#935, #998) — so a holder delayed before its flock still lands while one
// that never answers ends the test with a verdict before the suite's own panic.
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

// TestHoldWaitDeadline pins the wait's only bound (#998): half of what the run has left,
// Go's default when the run set none, and a verdict at once for an end already passed —
// never a wait pushed past now.
func TestHoldWaitDeadline(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name   string
		end    time.Time
		hasEnd bool
		want   time.Time
		late   bool // an end already passed must never push the wait past now
	}{
		{"half of what the run has left", now.Add(600 * time.Second), true, now.Add(300 * time.Second), false},
		{"Go's own default when the run set none", time.Time{}, false, now.Add(5 * time.Minute), false},
		{"an end already passed ends the wait at once", now.Add(-2 * time.Second), true, now.Add(-time.Second), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := holdWaitDeadline(now, c.end, c.hasEnd); !got.Equal(c.want) {
				t.Fatalf("deadline %v, want %v", got, c.want)
			} else if c.late && got.After(now) {
				t.Fatalf("deadline %v is after now; a passed end must end the wait at once", got)
			}
		})
	}
}

// TestAwaitHold pins the read the holder's answer comes through: a deadline that ends
// a silent holder (never an unbounded wait), a late "1" still accepted, EOF when the
// writer is gone, and a wrong byte that is not an answer (#998).
func TestAwaitHold(t *testing.T) {
	t.Parallel()
	pipe := func(t *testing.T) (*os.File, *os.File) {
		t.Helper()
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pr.Close(); pw.Close() })
		return pr, pw
	}
	t.Run("a silent holder is ended by the deadline", func(t *testing.T) {
		pr, _ := pipe(t)
		if err := awaitHold(pr, time.Now().Add(100*time.Millisecond)); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("got %v, want the deadline to end a holder that never answers", err)
		}
	})
	t.Run("a late answer is not a failure", func(t *testing.T) {
		pr, pw := pipe(t)
		go func() {
			time.Sleep(300 * time.Millisecond)
			pw.WriteString("1")
		}()
		if err := awaitHold(pr, time.Now().Add(time.Hour)); err != nil {
			t.Fatalf("a holder that answers late must land: %v", err)
		}
	})
	t.Run("a closed writer is EOF", func(t *testing.T) {
		pr, pw := pipe(t)
		pw.Close()
		if err := awaitHold(pr, time.Now().Add(time.Hour)); !errors.Is(err, io.EOF) {
			t.Fatalf("got %v, want EOF from a writer that closed without an answer", err)
		}
	})
	t.Run("a wrong byte is not an answer", func(t *testing.T) {
		pr, pw := pipe(t)
		pw.WriteString("0")
		if err := awaitHold(pr, time.Now().Add(time.Hour)); err == nil {
			t.Fatal(`a holder that answered "0" must not read as a landed hold`)
		}
	})
}

// TestHoldProcWaitsOutAHolderThatLocksLate is the reviewer's pause-before-flock case:
// the users file is locked exclusively for a second, so holdProc returning proves the
// child's shared lock waited for the release — a causal assertion, never a wall-clock
// bound (#998).
func TestHoldProcWaitsOutAHolderThatLocksLate(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), ".p.bridge.users")
	f, err := paths.OpenLockedFile(users, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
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

// TestArgvOfKeepsArgumentBoundaries: one argument holding spaces is one element, read
// from a process still running (holdProc), because an exited one has no command line
// left to read on Linux (#408).
func TestArgvOfKeepsArgumentBoundaries(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), ".p.bridge.users")
	p := holdProc(t, os.Args[0], users, "argv0", "60", "a b", "c")
	if argv, ok := argvOf(p.Process.Pid); !ok || len(argv) != 4 || argv[0] != "argv0" || argv[1] != "60" || argv[2] != "a b" || argv[3] != "c" {
		t.Fatalf("argv must read one element per argument, got %q %v", argv, ok)
	}
}

// TestEndRouteHoldSignalsOnlyTheRouteHold: endHold signals a PID only while the process
// table shows the binary's route hold on the users file, proven by the executable (comm
// ccmorph) and the exact operands — a reused PID or a look-alike argv may be
// another session's process, whose hold, and the bridge it keeps alive, would end with
// it (#408).
func TestEndRouteHoldSignalsOnlyTheRouteHold(t *testing.T) {
	t.Parallel()
	users := filepath.Join(t.TempDir(), ".p.bridge.users")
	other := exec.Command("sleep", "60") // a PID the system reused
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	go other.Wait()
	t.Cleanup(func() { other.Process.Kill() })
	EndRouteHold(strconv.Itoa(other.Process.Pid), users)
	if waitGone(other.Process.Pid, 1e9) {
		t.Fatal("endHold must never signal a PID that does not run the route's hold")
	}
	core := coreCopy(t)
	survives := func(name string, p *exec.Cmd) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			EndRouteHold(strconv.Itoa(p.Process.Pid), users)
			// a signalled process turns zombie until reaped, and Kill alone reads a
			// zombie as alive, so the check must reap: waitGone polls Wait4.
			if waitGone(p.Process.Pid, 1e9) {
				t.Fatal("endHold must never signal a process that is not the route's own hold")
			}
		})
	}
	survives("another program with the words in one argument", holdProc(t, os.Args[0], users, os.Args[0], "-c", "import time; time.sleep(60)", "--internal util route-hold "+users))
	survives("another program under the name ccmorph", holdProc(t, os.Args[0], users, core, "--internal", "util", "route-hold", users))
	survives("ccmorph holding another users file", holdProc(t, core, users+"x", core, "--internal", "util", "route-hold", users+"x"))
	survives("ccmorph with an extra operand", holdProc(t, core, users, core, "--internal", "util", "route-hold", users, "more"))
	// the joined command line cannot tell one operand from the words it spells: this
	// process holds another file whose name ends the way a route's argv does.
	survives("ccmorph holding a file named like the route's argv", func() *exec.Cmd {
		look := filepath.Join(t.TempDir(), "ccmorph --internal util route-hold "+users)
		if err := os.MkdirAll(filepath.Dir(look), 0o700); err != nil {
			t.Fatal(err)
		}
		return holdProc(t, core, look, core, "--internal", "util", "route-hold", look)
	}())
	t.Run("the route's own holder", func(t *testing.T) {
		t.Parallel()
		h := holdProc(t, core, users, core, "--internal", "util", "route-hold", users)
		EndRouteHold(strconv.Itoa(h.Process.Pid), users)
		if !waitGone(h.Process.Pid, 3e9) {
			t.Fatal("the route's own holder must still be ended")
		}
	})
}

// TestRouteHoldFlag runs the real verb through a core-named copy with
// CCMORPH_TEST_HOLD_USERS emptied, so TestMain takes the argv dispatch: the readiness
// byte comes before any watch, EOF ends a flagged hold, the unflagged form ignores
// stdin and still ends on SIGTERM, and a bad or extra operand is a usage error (#1022).
func TestRouteHoldFlag(t *testing.T) {
	t.Parallel()
	core := coreCopy(t)
	users := filepath.Join(t.TempDir(), ".gw.bridge.users")
	env := append(os.Environ(), "CCMORPH_TEST_HOLD_USERS=")
	start := func(t *testing.T, stdin io.Reader, args ...string) (*exec.Cmd, io.Reader, <-chan error) {
		t.Helper()
		cmd := exec.Command(core, append([]string{"--internal", "util", "route-hold"}, args...)...)
		cmd.Env = env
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
	// the wait is bounded by a verdict, never by the suite's own panic: a hold that
	// ignores its exit trigger fails here, not at the -timeout panic.
	exited := func(t *testing.T, done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("the hold did not end within the bound")
			return nil
		}
	}
	for _, flags := range [][]string{{routeHoldExitStdin}, {routeHoldExitStdin, routeHoldSubagent}} {
		t.Run("a hold flagged "+strings.Join(flags, " ")+" ends on stdin EOF", func(t *testing.T) {
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			cmd, stdout, done := start(t, pr, append([]string{users}, flags...)...)
			pr.Close() // the child holds its own read end
			readiness(t, stdout)
			if syscall.Kill(cmd.Process.Pid, 0) != nil {
				t.Fatal("the hold must stay up while its stdin is open")
			}
			pw.Close()
			if err := exited(t, done); err != nil {
				t.Fatalf("a hold whose stdin reached EOF must exit 0: %v", err)
			}
		})
	}
	t.Run("usage", func(t *testing.T) {
		for _, args := range [][]string{{users, "--bogus"}, {users, "a", "b"}, {users, routeHoldExitStdin, "--bogus"}} {
			cmd := exec.Command(core, append([]string{"--internal", "util", "route-hold"}, args...)...)
			cmd.Env = env
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(stderr.String(), "usage: ccmorph --internal util route-hold") {
				t.Errorf("%v: exit %v, stderr %q: want 2 and the usage line", args, err, stderr.String())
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
		time.Sleep(300 * time.Millisecond) // EOF has long been read; only a running process can be signalled
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("the unflagged hold must survive stdin EOF: %v", err)
		}
		if err := exited(t, done); err != nil {
			t.Fatalf("a signalled hold must exit 0: %v", err)
		}
	})
}
