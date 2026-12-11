package cli

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// Issue #1361 (GH-649, GH-837): the guard must be installable before the child
// exists, because the window between login.Start's spawn and the old
// after-the-fact signal.Notify is exactly where a terminal's SIGHUP/SIGTERM or
// a Ctrl-C killed ccmorph-core on the default disposition, skipping both
// `login failed` and the rollback that frees the name. A guard started with no
// child holds whatever arrives, and attach hands the child every held signal
// the moment it names one: the child dies of the signal the parent was meant to
// survive, and the caller's cancel path runs.
//
// It signals os.Getpid(), so it must not run in parallel: an unhandled SIGINT
// takes the whole test binary, and the point of this test is reaching the
// assertions (GH-837).
func TestSignInSignalGuardHoldsSignalUntilAttach(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			g := startSignInSignalGuard()
			defer g.release()
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			// The wait is bounded, never a premise: interrupted() flipping to
			// true is the proof the signal landed while the guard had no child
			// at all — before this loop ends no child exists to forward to —
			// so whatever kills the child below is the held signal itself.
			deadline := time.Now().Add(handoffForwardDeadline)
			for !g.interrupted() {
				if time.Now().After(deadline) {
					t.Fatalf("the guard never saw the %v sent to this process while it held no child", sig)
				}
				time.Sleep(time.Millisecond)
			}
			cmd := signInSignalGuardChild("block")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// The one-waiter shape of TestHandSignInSignalsReachTheChildNotThe
			// Parent: exactly one Wait, its outcome on a channel, and the child
			// is ours to clear on every path, so the binary never exits ahead
			// of the reap.
			gone := make(chan error, 1)
			reaped := make(chan struct{})
			go func() {
				defer close(reaped)
				gone <- cmd.Wait()
			}()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-reaped
			})
			// A nil attach keeps the guard holding instead of panicking or dropping pending.
			g.attach(nil)
			g.attach(cmd.Process)
			var err error
			select {
			case err = <-gone:
			case <-time.After(handoffForwardDeadline):
				t.Fatalf("the child outlived the %v the guard held before it existed: no forward within %v",
					sig, handoffForwardDeadline)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("the child outlived the held %v: %v", sig, err)
			}
			ws, ok := ee.ProcessState.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != sig {
				t.Fatalf("the child did not die of the held %v: %v", sig, err)
			}
			g.release()
			if !g.interrupted() {
				t.Fatal("release must not forget a signal the guard took")
			}
		})
	}
	t.Run("no signal leaves interrupted false", func(t *testing.T) {
		g := startSignInSignalGuard()
		defer g.release()
		cmd := signInSignalGuardChild("exit")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		gone := make(chan error, 1)
		go func() { gone <- cmd.Wait() }()
		g.attach(cmd.Process)
		select {
		case err := <-gone:
			if err != nil {
				t.Fatalf("controlled exit child failed: %v", err)
			}
		case <-time.After(handoffForwardDeadline):
			t.Fatal("controlled exit child never exited")
		}
		g.release()
		if g.interrupted() {
			t.Fatal("a sign-in that saw no signal must not read as cancelled")
		}
	})
}

// Issue #1361, the leg between two children: subBrowserLogin names the login
// child, then the readback child, and the login's Wait reaps the first before
// the second is attached. A signal landing in that leg has a guard still
// registered but no live child to take it — forwarding to the reaped login
// child silently drops it, and the readback child then waits forever on a
// signal that already arrived (the whole-gate hang this pins). The banked
// signal must be delivered the moment the next child exists: the child that
// dies of the signal is the proof, so interrupted() alone is never premise
// enough here.
func TestSignInSignalGuardReholdsForTheNextChild(t *testing.T) {
	for _, attachReapedFirst := range []bool{true, false} {
		name := "signal arrives on reaped slot"
		if !attachReapedFirst {
			name = "banked signal replayed to reaped slot"
		}
		t.Run(name, func(t *testing.T) {
			g := startSignInSignalGuard()
			defer g.release()
			// The first child exits on its own and is reaped: either it is
			// attached before the signal arrives (re-banking in the forward
			// goroutine) or attached after the signal is already banked
			// (re-banking in attach's replay loop).
			first := signInSignalGuardChild("exit")
			if err := first.Start(); err != nil {
				t.Fatal(err)
			}
			if err := first.Wait(); err != nil {
				t.Fatalf("controlled exit child failed: %v", err)
			}
			if attachReapedFirst {
				g.attach(first.Process)
			}
			if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			// Bounded wait as in TestSignInSignalGuardHoldsSignalUntilAttach:
			// the flag flipping proves the forwarding goroutine processed the
			// signal before the next attach runs.
			deadline := time.Now().Add(handoffForwardDeadline)
			for !g.interrupted() {
				if time.Now().After(deadline) {
					t.Fatal("the guard never saw the SIGTERM sent to this process")
				}
				time.Sleep(time.Millisecond)
			}
			if !attachReapedFirst {
				g.attach(first.Process)
			}
			// The next child is the proof of re-holding: attach must deliver
			// the banked SIGTERM, and only that signal can end this child.
			second := signInSignalGuardChild("block")
			if err := second.Start(); err != nil {
				t.Fatal(err)
			}
			gone := make(chan error, 1)
			reaped := make(chan struct{})
			go func() {
				defer close(reaped)
				gone <- second.Wait()
			}()
			t.Cleanup(func() {
				_ = second.Process.Kill()
				<-reaped
			})
			g.attach(second.Process)
			select {
			case err := <-gone:
				var ee *exec.ExitError
				if !errors.As(err, &ee) {
					t.Fatalf("the second child outlived the SIGTERM banked on the reaped first one: %v", err)
				}
				ws, ok := ee.ProcessState.Sys().(syscall.WaitStatus)
				if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
					t.Fatalf("the second child did not die of the banked SIGTERM: %v", err)
				}
			case <-time.After(handoffForwardDeadline):
				t.Fatal("the second child outlived the signal banked while the guard named a reaped child — the leg between the two children swallows signals again")
			}
		})
	}
}

// Issue #1361: release pairs signal.Stop with close and joins the forwarding
// goroutine, and calling it twice — the sign-in's explicit calls and its defer
// meet on every path — must neither panic nor leave the goroutine or the
// registration behind. If release ever hung on the join, this is the test that
// bounds it; if it panicked on the second call, the run goes red at once.
func TestSignInSignalGuardReleaseIsRepeatable(t *testing.T) {
	g := startSignInSignalGuard()
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.release()
		g.release()
		defer g.release() // the shape subBrowserLogin's defers leave behind
	}()
	select {
	case <-done:
	case <-time.After(handoffForwardDeadline):
		t.Fatal("release never joined the forwarding goroutine")
	}
	// With the handler off and the drain joined, a fresh guard still owns the
	// signals: the released one left nothing registered behind.
	next := startSignInSignalGuard()
	defer next.release()
	if next.interrupted() {
		t.Fatal("a fresh guard starts clean")
	}
}
