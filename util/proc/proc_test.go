package proc

import (
	"context"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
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

func TestStartTokenIdentifiesLiveProcess(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && !(runtime.GOOS == "freebsd" && runtime.GOARCH == "amd64") {
		t.Skip("no start-token reader for this platform")
	}
	pid := os.Getpid()
	started, ok := StartToken(pid)
	if !ok || started == "" || !ParentAlive(pid, started, StartToken) {
		t.Fatalf("own PID did not retain its start identity: %q, %v", started, ok)
	}
	if ParentAlive(pid, started+"-stale", StartToken) {
		t.Fatal("a live process with a mismatched start token was accepted")
	}
	for _, invalid := range []int{-1, 0, math.MaxInt32, math.MaxInt32 + 1} {
		if started, ok := StartToken(invalid); ok || started != "" {
			t.Errorf("StartToken(%d) = (%q, %v), want no token", invalid, started, ok)
		}
	}
}

func TestSignalIfSameRequiresVerifiedIdentity(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	pid := cmd.Process.Pid
	started, ok := StartToken(pid)
	if !ok || started == "" {
		t.Skip("process start token unavailable")
	}

	for _, tc := range []struct{ name, token string }{
		{"mismatch", started + "-stale"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if SignalIfSame(pid, tc.token, syscall.SIGKILL) || Probe(pid) != Alive {
				t.Fatal("unverified signal attempt or child no longer alive")
			}
		})
	}
	if !SignalIfSame(pid, started, syscall.SIGTERM) {
		t.Fatal("verified signal was not attempted")
	}
	_ = cmd.Wait()
	if got := cmd.ProcessState.Sys().(syscall.WaitStatus).Signal(); got != syscall.SIGTERM {
		t.Fatalf("child exit signal = %v, want SIGTERM (no unverified SIGKILL)", got)
	}
	for _, pid := range []int{pid, -1, 0, math.MaxInt32 + 1 + pid} {
		// Use signal 0 so a broken bounds check cannot terminate other processes.
		if SignalIfSame(pid, started, 0) {
			t.Errorf("accepted dead or invalid PID %d", pid)
		}
	}
}

func TestParentIdentity(t *testing.T) {
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	if got := Probe(child.Process.Pid); got != Gone {
		t.Fatalf("reaped child probe = %v, want Gone", got)
	}
	current := func(int) (string, bool) { return "start", true }
	unreadable := func(int) (string, bool) { return "stale", false }
	empty := func(int) (string, bool) { return "", true }
	for _, tc := range []struct {
		name      string
		pid       int
		started   string
		readStart func(int) (string, bool)
		alive     bool
	}{
		{"inaccessible PID 1", 1, "", nil, false},
		{"gone", child.Process.Pid, "start", current, false},
		{"same process", os.Getpid(), "start", current, true},
		{"reused PID", os.Getpid(), "stale", current, false},
		{"unreadable start", os.Getpid(), "start", unreadable, true},
		{"empty start", os.Getpid(), "start", empty, true},
		{"no start expected", os.Getpid(), "", unreadable, true},
		{"no start reader", os.Getpid(), "start", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.pid == 1 && Probe(1) == Alive {
				t.Skip("PID 1 is signalable in this environment")
			}
			if got := ParentAlive(tc.pid, tc.started, tc.readStart); got != tc.alive {
				t.Fatalf("ParentAlive = %t, want %t", got, tc.alive)
			}
			synctest.Test(t, func(t *testing.T) {
				stop := make(chan struct{})
				calls := 0
				go WatchParent(tc.pid, tc.started, tc.readStart, time.Second, stop, func() { calls++ })
				synctest.Wait()
				initial := calls
				close(stop)
				synctest.Wait()
				want := 1
				if tc.alive {
					want = 0
				}
				if initial != want || calls != want {
					t.Fatalf("onGone calls at startup and after stop = %d, %d; want %d each", initial, calls, want)
				}
			})
		})
	}
}

func TestWatchParentDetectsLaterPIDReuse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop, gone := make(chan struct{}), make(chan struct{})
		defer close(stop)
		replaced := make(chan struct{})
		const interval = time.Second
		go WatchParent(os.Getpid(), "start", func(int) (string, bool) {
			select {
			case <-replaced:
				return "replacement", true
			default:
				return "start", true
			}
		}, interval, stop, func() { close(gone) })
		synctest.Wait()
		select {
		case <-gone:
			t.Fatal("watcher rejected the original parent")
		default:
		}
		close(replaced)
		time.Sleep(interval) // synctest advances a virtual clock, not wall time.
		synctest.Wait()
		select {
		case <-gone:
		default:
			t.Fatal("watcher did not detect the replacement on the next tick")
		}
	})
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

func TestTermSignalsReturnsFreshCopyOfFourSignals(t *testing.T) {
	t.Parallel()
	got := TermSignals()
	want := []os.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT}
	if !slices.Equal(got, want) {
		t.Fatalf("TermSignals() = %v, want %v", got, want)
	}
	got[0] = nil
	if TermSignals()[0] != syscall.SIGHUP {
		t.Fatal("mutating returned slice affected TermSignals()")
	}
}

func TestWatchTermSignals(t *testing.T) {
	// Keep this process alive if the watcher fails to subscribe.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	defer signal.Stop(guard)
	sigs, stop := WatchTermSignals()
	defer stop()
	if cap(sigs) != 4 {
		t.Fatalf("signal buffer = %d, want 4", cap(sigs))
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sigs:
		if got != syscall.SIGTERM {
			t.Fatalf("signal = %v, want SIGTERM", got)
		}
	case <-time.After(time.Second):
		t.Fatal("watcher did not deliver SIGTERM")
	}
}

func TestStopGroupEscalatesAndDrainsDescendants(t *testing.T) {
	t.Parallel()
	// Invalid pgids are harmless no-ops.
	if !WaitGroupGone(0, 10*time.Millisecond) || !WaitGroupGone(-1, 10*time.Millisecond) {
		t.Fatal("WaitGroupGone should report Gone for invalid pgids")
	}
	StopGroup(0, nil, 10*time.Millisecond)
	DrainGroup(0, 10*time.Millisecond)

	// Stubborn leader traps SIGTERM and spawns a background sleeper in the same group.
	cmd := exec.Command("/bin/sh", "-c", "trap '' TERM; sleep 60 & exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		<-exited
	})

	// Zero-duration WaitGroupGone reports false while the group is alive.
	if WaitGroupGone(pgid, 0) {
		t.Fatalf("WaitGroupGone(%d, 0) = true for live group", pgid)
	}

	StopGroup(pgid, exited, 100*time.Millisecond)
	if got := ProbeGroup(pgid); got != Gone {
		t.Fatalf("group %d still %v after StopGroup", pgid, got)
	}
}

func TestDrainGroupWithZeroWaitConfirmsExit(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	pgid := cmd.Process.Pid
	if got := ProbeGroup(pgid); got != Alive {
		t.Fatalf("group before DrainGroup = %v, want Alive", got)
	}
	DrainGroup(pgid, 0)
	if got := ProbeGroup(pgid); got != Gone {
		t.Fatalf("group after DrainGroup = %v, want Gone", got)
	}
}

func TestBoundedHelpersReapDescendantsAndBoundWaits(t *testing.T) {
	t.Parallel()
	cmd := BoundedCmd(context.Background(), "true")
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("Cancel before Start: %v", err)
	}
	gcmd := exec.CommandContext(context.Background(), "true")
	IsolateGracefulCmd(gcmd, time.Second)
	if err := gcmd.Cancel(); err != nil {
		t.Fatalf("IsolateGracefulCmd Cancel before Start: %v", err)
	}
	if gcmd.WaitDelay != time.Second || gcmd.SysProcAttr == nil || !gcmd.SysProcAttr.Setpgid {
		t.Fatalf("IsolateGracefulCmd did not set Setpgid and grace WaitDelay")
	}
	if out, err := RunOutput(context.Background(), "/bin/sh", "-c", "printf ok"); err != nil || string(out) != "ok" {
		t.Fatalf("RunOutput = (%q, %v), want (ok, nil)", out, err)
	}
	if out, err := RunCombinedOutput(context.Background(), "/bin/sh", "-c", "printf err >&2"); err != nil || !strings.Contains(string(out), "err") {
		t.Fatalf("RunCombinedOutput = (%q, %v), want err", out, err)
	}
	if err := Run(context.Background(), "true"); err != nil {
		t.Fatalf("Run(true) = %v", err)
	}

	// A child that spawns a 60 s sleeper holding stdout must finish promptly when
	// ctx expires instead of waiting 60 s for the leaked pipe.
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := RunOutput(ctx, "/bin/sh", "-c", "sleep 60 & exec sleep 60")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("RunOutput hung %v waiting on descendant holding stdout", elapsed)
	}
}
