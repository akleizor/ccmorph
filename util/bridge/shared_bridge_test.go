package bridge

import (
	"context"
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

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

func TestAcquireBridgeRefusesFIFORecordBeforeStarting(t *testing.T) {
	root, name := t.TempDir(), "profile"
	d := bridgeDaemon(root, name)
	if err := syscall.Mkfifo(d.State, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := AcquireBridge(context.Background(), root, name, "", func() (string, string, string, string, bool) {
		t.Fatal("started a bridge despite an unreadable record")
		return "", "", "", "", false
	})
	if !errors.Is(err, paths.ErrNotRegular) {
		t.Fatalf("want non-regular record error, got %v", err)
	}

	// Keep a reader open so an in-place write fails the assertion, not by hanging.
	reader, err := os.OpenFile(d.State, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := d.WriteRecord("123", "456", "key", "tmp"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.ReadRecord(); err != nil || got != "123 456 key tmp" {
		t.Fatalf("FIFO was not replaced with a complete record: %q, %v", got, err)
	}
}

// bridgeProc starts a stand-in for a bridge: a shell blocked on a pipe whose
// argv carries the rendered config path, as cliproxyapi's -config argument
// does, so the ownership check reads it as ours. It returns only after the
// child writes to a pipe from its new image, so exec has published the argv
// without polling or a wall-clock deadline.
func bridgeProc(t *testing.T, tmp string) *exec.Cmd {
	t.Helper()
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	holdR, holdW, err := os.Pipe()
	if err != nil {
		readyR.Close()
		readyW.Close()
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `printf r >&3; read x`)
	cmd.Args[0] = filepath.Join(tmp, "config.yaml")
	cmd.Stdin = holdR
	cmd.ExtraFiles = []*os.File{readyW}
	if err := cmd.Start(); err != nil {
		readyR.Close()
		readyW.Close()
		holdR.Close()
		holdW.Close()
		t.Fatal(err)
	}
	readyW.Close()
	go cmd.Wait()
	t.Cleanup(func() {
		cmd.Process.Kill()
		holdR.Close()
		holdW.Close()
		readyR.Close()
	})
	var ready [1]byte
	if _, err := io.ReadFull(readyR, ready[:]); err != nil {
		t.Fatalf("the fake bridge (pid %d, tmp %s) exited before it exec'd: %v", cmd.Process.Pid, tmp, err)
	}
	readyR.Close()
	// The kernel read can still answer transiently — doubt, or an injected
	// parent argv before exec — and production treats both as alive and
	// retries (#409, #867). Retry the ownership check without sleeping; the
	// pipe already closed the real exec window, so only an injected transient
	// remains, and a persistent certainly-not-ours answer is a broken fixture.
	var yours, known bool
	for i := 0; i < 20; i++ {
		yours, known = owns("", cmd.Process.Pid, tmp)
		if yours {
			return cmd
		}
	}
	if known {
		t.Fatalf("the fake bridge (pid %d, tmp %s) must read as ours", cmd.Process.Pid, tmp)
	}
	return cmd // doubt throughout: a read that never answered is not fatal here either
}

// The fake bridge must not demand a certainty production never asks for.
// The kernel read answers two transient ways for a pid just started: doubt
// (#409) — #409 made owns() answer known=false when the read cannot answer
// for a live pid, the way procImage's two syscalls can leave it after the
// process left in between, and answers() treats doubt as alive and retries —
// and the fork/exec publish window: the pid exists but has not exec'd the
// bridge yet, so the read answers certainly-not-ours with the argv the child
// still carries from the parent. A one-shot check obeys either answer and
// failed this suite under gate load; the wait must outlast both (#867).
func TestBridgeProcWaitsThroughATransientRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(pid int) ([]string, bool)
	}{
		{"doubt", func(int) ([]string, bool) { return nil, false }},
		{"the parent's argv before exec", func(int) ([]string, bool) { return os.Args, true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := filepath.Join(t.TempDir(), "ccmorph-bridge-1")
			orig := argvOfPID
			reads := 0
			argvOfPID = func(pid int) ([]string, bool) {
				reads++
				if reads == 1 {
					return tc.read(pid) // transient: the first read cannot answer for the bridge yet
				}
				return orig(pid)
			}
			t.Cleanup(func() { argvOfPID = orig })
			cmd := bridgeProc(t, tmp)
			if reads < 2 {
				t.Fatalf("one transient read must be waited out, not obeyed: reads=%d", reads)
			}
			if yours, known := owns("", cmd.Process.Pid, tmp); !known || !yours {
				t.Fatal("the fake bridge must read as ours once the transient read is retried")
			}
		})
	}
}

// The core's agy bridge carries no config.yaml: its scratch dir is named by a
// --tmp operand, and a release must still prove the pid runs this bridge.
func TestOwnsReadsTheAgyBridgesTmpOperand(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "ccmorph-bridge-2")
	orig := argvOfPID
	argvOfPID = func(int) ([]string, bool) {
		return []string{"/x/ccmorph-core", "agy-serve", "--port", "4101", "--tmp", tmp, "--agy", "/y/agy"}, true
	}
	t.Cleanup(func() { argvOfPID = orig })
	if yours, known := owns("", 4242, tmp); !known || !yours {
		t.Fatalf("the agy bridge's own --tmp operand must read as ours: yours=%v known=%v", yours, known)
	}
	if yours, _ := owns("", 4242, tmp+"-other"); yours {
		t.Fatal("another bridge's scratch dir must not read as ours")
	}
}

// stubProbe makes every launch this test starts ask f instead of a real port.
func stubProbe(t *testing.T, f func(port, key string) bool) {
	t.Helper()
	probeBridge = f
	t.Cleanup(func() { probeBridge = probeModelListing })
}

// Two sessions of one provider profile share one bridge; the last one out stops it (#250).
// The bridge is a sleep process plus an in-process listing: bridgeStart has its own test.
//
// The lifecycle check expects one start for two
// sessions, the first release leaves it running, the last stops it and removes
// the handle, and a later launch starts a new one. Two things moved: the
// listing is a stub because a sandbox may refuse loopback ports, and the fake
// bridge carries <tmp>/config.yaml in its argv because Release now re-reads
// the process table before it signals a PID (#294).
func TestTwoSessionsShareOneBridge(t *testing.T) {
	for _, parent := range []string{"tmp", "Application Support"} {
		t.Run(parent, func(t *testing.T) {
			root := t.TempDir()
			stubProbe(t, func(port, key string) bool { return port == "4100" && key == "k" })
			starts := 0
			var procs []*exec.Cmd
			start := func() (pid, port, key, tmp string, ok bool) {
				starts++
				tmp = filepath.Join(root, parent, "ccmorph-bridge-"+strconv.Itoa(starts))
				procs = append(procs, bridgeProc(t, tmp))
				return strconv.Itoa(procs[len(procs)-1].Process.Pid), "4100", "k", tmp, true
			}
			t.Cleanup(func() {
				for _, c := range procs {
					c.Process.Kill()
				}
			})
			auth := filepath.Join(root, "p")
			a, ok1, err1 := AcquireBridge(context.Background(), root, "p", "", start)
			b, ok2, err2 := AcquireBridge(context.Background(), root, "p", "", start)
			if !ok1 || !ok2 || err1 != nil || err2 != nil || starts != 1 || a.PID != b.PID {
				t.Fatalf("want one bridge for two sessions: ok=%v,%v err=%v,%v starts=%d", ok1, ok2, err1, err2, starts)
			}
			pid, _ := strconv.Atoi(a.PID)
			a.ReleaseContext(t.Context(), auth)
			if syscall.Kill(pid, 0) != nil {
				t.Fatal("the bridge must keep running while a session still uses it")
			}
			b.ReleaseContext(t.Context(), auth)
			if !waitGone(pid, 3e9) {
				t.Fatal("the last session out must stop the bridge")
			}
			if _, err := os.Stat(filepath.Join(root, ".p.bridge")); err == nil {
				t.Fatal("the handle must be removed with the bridge")
			}
			c, _, _ := AcquireBridge(context.Background(), root, "p", "", start)
			defer c.ReleaseContext(t.Context(), auth)
			if starts != 2 {
				t.Fatal("a launch after the last release must start a new bridge")
			}
		})
	}
}

// A launch's probe is a question about one pid, so it must not pay for every
// process on the machine: answers() asks owns() once per try, and a bridge that
// never answers must not buy three whole-table walks before it is called dead.
func TestAnswersDoesNotWalkTheWholeProcessTable(t *testing.T) {
	root := t.TempDir()
	tmp := filepath.Join(root, "ccmorph-bridge-1")
	// Hold the fork/exec publish window open for the first reads after the
	// bridge starts: the child still carries the parent's argv, certainly not
	// ours, until exec publishes config.yaml. The fixture must wait that window
	// out before probing; reading on the parent's argv stops the retry at one.
	origArgv := argvOfPID
	reads := 0
	argvOfPID = func(pid int) ([]string, bool) {
		reads++
		if reads <= 2 {
			return os.Args, true
		}
		return origArgv(pid)
	}
	t.Cleanup(func() { argvOfPID = origArgv })
	cmd := bridgeProc(t, tmp)

	probes := 0
	stubProbe(t, func(port, key string) bool { probes++; return false })
	// Place a tripwire `ps` on PATH so any whole-table process scan fails loudly.
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	walkFile := filepath.Join(root, "ps-walked")
	if err := os.WriteFile(filepath.Join(bin, "ps"), []byte("#!/bin/sh\necho walked >> '"+walkFile+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	readsBefore := reads

	if alive, _, _, _, _ := probeLiveBridge("", strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, false); alive {
		t.Fatal("a bridge that never answers must not read as serving")
	}
	if probes != bridgeProbeTries {
		t.Fatalf("the read must see the bounded retry run: %d probes, want %d", probes, bridgeProbeTries)
	}
	if reads-readsBefore != bridgeProbeTries+1 {
		t.Fatalf("expected %d single-pid argv reads, got %d", bridgeProbeTries+1, reads-readsBefore)
	}
	if _, err := os.Stat(walkFile); err == nil {
		t.Fatal("one probe of one pid walked the whole process table via ps")
	}
}

// A recorded bridge that does not answer the probe while another session holds
// it is joined, not killed and doubled (#294).
func TestASlowBridgeAnotherSessionHoldsIsJoinedNotKilled(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	starts := 0
	start := func() (pid, port, key, tmp string, ok bool) {
		starts++
		tmp = filepath.Join(root, "ccmorph-bridge-"+strconv.Itoa(starts))
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	auth := filepath.Join(root, "p")
	a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	stubProbe(t, func(port, key string) bool { return false }) // the bridge goes quiet
	b, ok2, err2 := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok2 || err2 != nil || starts != 1 || b.PID != a.PID {
		t.Fatalf("a slow bridge another session holds must be joined: ok=%v err=%v starts=%d pid=%s/%s", ok2, err2, starts, a.PID, b.PID)
	}
	pid, _ := strconv.Atoi(a.PID)
	a.ReleaseContext(t.Context(), auth)
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the slow bridge must keep running while a session still uses it")
	}
	b.ReleaseContext(t.Context(), auth)
	if !waitGone(pid, 3e9) {
		t.Fatal("the last session out must stop the slow bridge")
	}
}

// A recorded bridge that never answers and that no session holds is replaced
// after a bounded retry, not joined.
func TestAnUnansweringBridgeNobodyHoldsIsReplaced(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	starts := 0
	start := func() (pid, port, key, tmp string, ok bool) {
		starts++
		tmp = filepath.Join(root, "ccmorph-bridge-"+strconv.Itoa(starts))
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	auth := filepath.Join(root, "p")
	a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	old, _ := strconv.Atoi(a.PID)
	a.Users.Close() // the first session ends without Release
	a.Users = nil
	probes := 0
	stubProbe(t, func(port, key string) bool { probes++; return false })
	b, ok2, err2 := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok2 || err2 != nil || starts != 2 || b.PID == a.PID {
		t.Fatalf("a dead bridge nobody holds must be replaced: ok=%v err=%v starts=%d", ok2, err2, starts)
	}
	if !waitGone(old, 3e9) {
		t.Fatal("the unanswering bridge must be stopped once no session holds it")
	}
	if probes != bridgeProbeTries {
		t.Fatalf("want %d bounded probe tries, got %d", bridgeProbeTries, probes)
	}
	b.ReleaseContext(t.Context(), auth)
}

// The last session out signals a PID only while it still runs this bridge;
// a PID the system reused belongs to someone else (#294).
func TestReleaseNeverSignalsAPidNotRunningTheBridge(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	start := func() (pid, port, key, tmp string, ok bool) {
		tmp = filepath.Join(root, "ccmorph-bridge-1")
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	auth := filepath.Join(root, "p")
	a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	other := exec.Command("sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	go other.Wait()
	t.Cleanup(func() { other.Process.Kill() })
	a.PID = strconv.Itoa(other.Process.Pid) // the bridge died and the PID came back
	a.ReleaseContext(t.Context(), auth)
	if syscall.Kill(other.Process.Pid, 0) != nil {
		t.Fatal("release must never signal a PID that does not run this bridge")
	}
	if _, err := os.Stat(a.TmpDir); err == nil {
		t.Fatal("release still removes the bridge's config dir")
	}
}

// A process table that cannot answer for the recorded bridge's PID proves
// nothing: the last session out must not read that as death and remove the
// record and config of a live bridge, or the next launch starts a second on
// the same auth dir (#409).
func TestReleaseKeepsALiveBridgeTheProcessTableCannotAnswerFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func(pid int) ([]string, bool)
	}{
		// An unreadable table and a row without argv both reach the ownership
		// check as a read that answered nothing.
		{"unreadable table", func(int) ([]string, bool) { return nil, false }},
		{"row without argv", func(int) ([]string, bool) { return []string{}, false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stubProbe(t, func(port, key string) bool { return true })
			starts := 0
			start := func() (pid, port, key, tmp string, ok bool) {
				starts++
				tmp = filepath.Join(root, "ccmorph-bridge-"+strconv.Itoa(starts))
				cmd := bridgeProc(t, tmp)
				return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
			}
			auth := filepath.Join(root, "p")
			a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
			if !ok || err != nil {
				t.Fatalf("first launch: ok=%v err=%v", ok, err)
			}
			pid, _ := strconv.Atoi(a.PID)
			// The bridge runs; the table now answers nothing for its PID.
			orig := argvOfPID
			argvOfPID = func(int) ([]string, bool) { return tc.read(pid) }
			t.Cleanup(func() { argvOfPID = orig })
			a.ReleaseContext(t.Context(), auth)
			if syscall.Kill(pid, 0) != nil {
				return // release stopped it, which also never orphans it
			}
			if _, err := os.Stat(a.TmpDir); err != nil {
				t.Fatal("release removed the config of a live bridge it could not identify")
			}
			if _, err := os.Stat(filepath.Join(root, ".p.bridge")); err != nil {
				t.Fatal("release removed the record of a live bridge it could not identify")
			}
			// The next launch must join the recorded bridge, never start a second.
			b, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
			if !ok || err != nil || starts != 1 || b.PID != a.PID {
				t.Fatalf("the next launch must join the live bridge: ok=%v err=%v starts=%d pid=%s/%s", ok, err, starts, a.PID, b.PID)
			}
			b.ReleaseContext(t.Context(), auth)
		})
	}
}

// A recorded PID that is certainly gone is dead, not doubt: the last session
// out still removes the record and config, so they do not outlive the bridge
// they describe (#409).
func TestReleaseCleansUpAfterABridgeThatIsGone(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	start := func() (pid, port, key, tmp string, ok bool) {
		tmp = filepath.Join(root, "ccmorph-bridge-1")
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	auth := filepath.Join(root, "p")
	a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	gone := exec.Command("sleep", "60")
	if err := gone.Start(); err != nil {
		t.Fatal(err)
	}
	gone.Process.Kill()
	gone.Wait()
	a.PID = strconv.Itoa(gone.Process.Pid) // the recorded bridge died
	a.ReleaseContext(t.Context(), auth)
	if _, err := os.Stat(filepath.Join(root, ".p.bridge")); err == nil {
		t.Fatal("a dead bridge's record must not outlive it")
	}
	if _, err := os.Stat(a.TmpDir); err == nil {
		t.Fatal("a dead bridge's config dir must not outlive it")
	}
}

// AcquireBridge creates a missing root directory (0700) so an agy-only state
// home that never ran cliproxyapi's providerLogin can start its bridge (#1238).
func TestAcquireBridgeHonorsDeadlineOnContendedLocks(t *testing.T) {
	for _, name := range []string{"profile mutex", "profile users", "instance users"} {
		t.Run(name, func(t *testing.T) {
			root, tmp := t.TempDir(), t.TempDir()
			d := bridgeDaemon(root, "p")
			path := map[string]string{
				"profile mutex": d.MutexPath(), "profile users": d.UsersPath(),
				"instance users": BridgeHoldersPath(tmp),
			}[name]
			peer, err := paths.OpenLockedFile(path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			started := false
			done := make(chan error, 1)
			go func() {
				b, ok, err := AcquireBridge(ctx, root, "p", "", func() (string, string, string, string, bool) {
					started = true
					return "0", "4100", "k", tmp, true
				})
				if b != nil || ok {
					done <- fmt.Errorf("returned a bridge despite the contended %s lock", name)
					return
				}
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) || started != (name == "instance users") {
					t.Fatalf("AcquireBridge started=%v, error=%v; want deadline on %s", started, err, name)
				}
			case <-time.After(time.Second):
				peer.Close()
				<-done
				t.Fatalf("AcquireBridge waited past its deadline for %s", name)
			}
		})
	}
}

func TestRouteHoldRefusesContendedUsersLock(t *testing.T) {
	users := filepath.Join(t.TempDir(), "bridge.users")
	peer, err := paths.OpenLockedFile(users, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	done := make(chan int, 1)
	go func() {
		done <- util.MainWithVerbs([]string{"route-hold", users, "--exit-on-stdin-eof"}, strings.NewReader(""), io.Discard, io.Discard, nil)
	}()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("route-hold exit = %d, want 1 while the users file is locked", code)
		}
	case <-time.After(2 * paths.LockWait):
		peer.Close()
		<-done
		t.Fatal("route-hold waited past its lock budget")
	}
}

func TestAcquireBridgeCreatesMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "auth")
	stubProbe(t, func(port, key string) bool { return port == "4100" && key == "k" })
	start := func() (pid, port, key, tmp string, ok bool) {
		tmp = filepath.Join(root, "ccmorph-bridge-1")
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	b, ok, err := AcquireBridge(context.Background(), root, "agyprof", "", start)
	if !ok || err != nil {
		t.Fatalf("AcquireBridge with missing root %s: ok=%v err=%v", root, ok, err)
	}
	t.Cleanup(func() { b.ReleaseContext(context.WithoutCancel(t.Context()), filepath.Join(root, "agyprof")) })
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		t.Fatalf("root dir %s missing after AcquireBridge: %v", root, err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Fatalf("root dir mode = %04o, want 0700", perm)
	}
}

// RetireRoute signals the bridge its handle names only while the process
// table shows that PID running it: a number the system reused belongs to
// someone else, and the record may name a bridge another session still uses
// (#408).
func TestRetireRouteNeverSignalsAPidNotRunningTheBridge(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	auth := filepath.Join(root, "p")
	tmp := filepath.Join(root, "ccmorph-bridge-1")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	record := BridgeFiles(root, "p")[0]
	sleep := func(t *testing.T) *exec.Cmd {
		t.Helper()
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait()
		t.Cleanup(func() { cmd.Process.Kill() })
		return cmd
	}
	t.Run("the record names the handle", func(t *testing.T) {
		other := sleep(t)
		want := strconv.Itoa(other.Process.Pid) + " 4100 k " + tmp
		if err := os.WriteFile(record, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		RetireRoute(t.Context(), auth, strconv.Itoa(other.Process.Pid), tmp, "")
		if syscall.Kill(other.Process.Pid, 0) != nil {
			t.Fatal("retirement must never signal a PID that does not run this bridge")
		}
		if raw, err := os.ReadFile(record); err != nil || string(raw) != want {
			t.Fatalf("the record must stay for the bridge it names: %v %q", err, raw)
		}
		if _, err := os.Stat(tmp); err != nil {
			t.Fatal("the config dir of a bridge that may still run must stay")
		}
	})
	t.Run("no auth directory", func(t *testing.T) {
		other := sleep(t)
		RetireRoute(t.Context(), "", strconv.Itoa(other.Process.Pid), tmp, "")
		if syscall.Kill(other.Process.Pid, 0) != nil {
			t.Fatal("retirement must never signal a PID that does not run this bridge")
		}
	})
	t.Run("audit22 peer owns the mutex", func(t *testing.T) {
		root := t.TempDir()
		auth := filepath.Join(root, "p")
		record := BridgeFiles(root, "p")[0]
		tmp := filepath.Join(root, "ccmorph-bridge-2")
		child := bridgeProc(t, tmp)
		pid := strconv.Itoa(child.Process.Pid)
		want := pid + " 4100 k " + tmp
		if err := os.WriteFile(record, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		peer, err := paths.OpenLockedFile(bridgeDaemon(root, "p").MutexPath(), os.O_CREATE|os.O_RDWR, syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		done := make(chan struct{})
		go func() {
			RetireRoute(ctx, auth, pid, tmp, "")
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			_ = peer.Close()
			<-done
			t.Fatal("retirement waited past its deadline for the peer's mutex")
		}
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal("retirement returned before the contended wait's deadline")
		}
		if raw, err := os.ReadFile(record); err != nil || string(raw) != want {
			t.Fatalf("retirement changed the active bridge record: %v %q", err, raw)
		}
		if proc.Probe(child.Process.Pid) != proc.Alive {
			t.Fatal("retirement stopped the bridge while the peer held the mutex")
		}
	})
	t.Run("a PID that is gone", func(t *testing.T) {
		gone := exec.Command("sleep", "60")
		if err := gone.Start(); err != nil {
			t.Fatal(err)
		}
		gone.Process.Kill()
		gone.Wait()
		want := strconv.Itoa(gone.Process.Pid) + " 4100 k " + tmp
		if err := os.WriteFile(record, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		RetireRoute(t.Context(), auth, strconv.Itoa(gone.Process.Pid), tmp, "")
		if _, err := os.Stat(record); err == nil {
			t.Fatal("a dead bridge's record must not outlive it")
		}
		if _, err := os.Stat(tmp); err == nil {
			t.Fatal("a dead bridge's config dir must not outlive it")
		}
		if _, err := os.Stat(bridgeDaemon(root, "p").MutexPath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retirement must not create a missing mutex: %v", err)
		}
	})
}

func TestMain(m *testing.M) {
	if users := os.Getenv("CCMORPH_TEST_HOLD_USERS"); users != "" {
		os.Exit(util.MainWithVerbs([]string{"route-hold", users}, nil, os.Stdout, io.Discard, nil))
	}
	if len(os.Args) > 2 && os.Args[1] == "util" && os.Args[2] == "route-hold" {
		os.Exit(util.MainWithVerbs(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, nil))
	}
	// Re-executed race binaries need not sleep before exiting.
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	// Resolve bundled manifests exactly as an installed binary does.
	lib, err := filepath.Abs("../../lib")
	if err != nil {
		panic(err)
	}
	os.Setenv("CCMORPH_LIB_DIR", lib)
	// The signal fixture inherits the suite home and exits directly.
	if os.Getenv("CCMORPH_TEST_BRIDGE_BANNER_SIGNAL") == "1" {
		os.Exit(m.Run())
	}
	home, err := os.MkdirTemp("", "ccmorph-bridge-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	rc := m.Run()
	os.RemoveAll(home)
	os.Exit(rc)
}

// A session that outlives its profile's rm puts none of the bridge files back.
func TestReleaseAfterRmLeavesNoBridgeFile(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	start := func() (pid, port, key, tmp string, ok bool) {
		tmp = filepath.Join(root, "ccmorph-bridge-1")
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	auth := filepath.Join(root, "p")
	a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	for _, p := range BridgeFiles(root, "p") {
		if os.Remove(p) != nil {
			t.Fatalf("rm removes %s", p)
		}
	}
	a.ReleaseContext(t.Context(), auth)
	if left, _ := filepath.Glob(filepath.Join(root, ".p.bridge*")); len(left) != 0 {
		t.Fatalf("release recreated bridge state after rm: %v", left)
	}
}

// A bridge whose handle could not be written is stopped before the launch
// reports, so the next launch never finds two bridges on one auth dir (#294).
func TestAnUnrecordedBridgeIsStopped(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	started := 0
	start := func() (pid, port, key, tmp string, ok bool) {
		tmp = filepath.Join(root, "ccmorph-bridge-1")
		cmd := bridgeProc(t, tmp)
		started = cmd.Process.Pid
		// The record was absent during lookup; block publication after start.
		if err := os.MkdirAll(filepath.Join(root, ".p.bridge", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		return strconv.Itoa(started), "4100", "k", tmp, true
	}
	_, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if ok || err == nil || err == ErrBridgeNotStarted {
		t.Fatalf("a handle that cannot be written must fail the launch: ok=%v err=%v", ok, err)
	}
	if started == 0 || !waitGone(started, 3e9) {
		t.Fatal("the unrecorded bridge must be stopped")
	}
}

// A handle nobody can read while another session holds the bridge is refused
// loudly: a second bridge on the same auth dir would sign the profile out.
func TestAnUnreadableRecordWhileHeldIsRefusedLoudly(t *testing.T) {
	root := t.TempDir()
	stubProbe(t, func(port, key string) bool { return true })
	starts := 0
	start := func() (pid, port, key, tmp string, ok bool) {
		starts++
		cmd := bridgeProc(t, filepath.Join(root, "ccmorph-bridge-"+strconv.Itoa(starts)))
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", filepath.Dir(cmd.Args[0]), true
	}
	auth := filepath.Join(root, "p")
	a, ok, err := AcquireBridge(context.Background(), root, "p", "", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	pid, _ := strconv.Atoi(a.PID)
	if os.WriteFile(filepath.Join(root, ".p.bridge"), []byte("garbage"), 0o600) != nil {
		t.Fatal("could not write the garbage handle")
	}
	_, ok2, err2 := AcquireBridge(context.Background(), root, "p", "", start)
	if ok2 || err2 == nil || err2 == ErrBridgeNotStarted {
		t.Fatalf("an unreadable record while held must be refused: ok=%v err=%v", ok2, err2)
	}
	if starts != 1 {
		t.Fatalf("no second bridge may start: starts=%d", starts)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the bridge another session holds must keep running")
	}
	a.ReleaseContext(t.Context(), auth)
}

// fdDir lists this process's open descriptor numbers on Linux (a link to
// /proc/self/fd) and on macOS (fdesc) alike. Only the numbers are read from
// it: macOS's fdesc gives a stat of /dev/fd/N its own device number, so the
// file behind each descriptor is read with fstat on the descriptor itself,
// which names the file's real device and inode on both systems.
const fdDir = "/dev/fd"

// fdsNaming is how many of this process's descriptors are open on the file
// whose fstat is want, matched by device and inode: it is how the test below
// sees Release open the mutex without a hook in Release itself.
func fdsNaming(t *testing.T, want syscall.Stat_t) int {
	t.Helper()
	var (
		entries []os.DirEntry
		err     error
	)
	for range 10 {
		entries, err = os.ReadDir(fdDir)
		if !errors.Is(err, syscall.EINVAL) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Dev == want.Dev && st.Ino == want.Ino {
			n++
		}
	}
	return n
}

// GH-837 (merge gate, c513c37): rm takes a profile's bridge files while a
// session of it still runs. That session's Release opened the old mutex before
// the unlink; a fresh launch then made a new mutex and is starting its bridge.
// The old Release must finish on the generation it owns, the old mutex and its
// own users lock, and never queue on the fresh bridge's mutex and then remove
// the fresh record: a bridge left running with no record lets the next launch
// start a second one on the same auth directory (#250).
func TestAReleaseQueuedOnARemovedMutexLeavesTheNextBridgesRecord(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := BridgeFiles(root, "p")
	old, ok, err := AcquireBridge(context.Background(), root, "p", "", func() (string, string, string, string, bool) {
		return "0", "4100", "stub", filepath.Join(root, "old"), true
	})
	if err != nil || !ok {
		t.Fatalf("the old bridge must start: ok=%v err=%v", ok, err)
	}
	mu, err := os.OpenFile(files[1], os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer mu.Close()
	var muStat syscall.Stat_t
	if err := syscall.Fstat(int(mu.Fd()), &muStat); err != nil {
		t.Fatal(err)
	}
	// AcquireBridge closed its own descriptor on the mutex, so the count sees
	// only this test's one now. Any other count means it could not see
	// Release open the mutex either: that is a broken test, never a skip, so
	// the interleaving below runs on Linux and macOS alike.
	if n := fdsNaming(t, muStat); n != 1 {
		t.Fatalf("%s must show this test's own descriptor on the mutex and no other before Release; it shows %d", fdDir, n)
	}
	if err := syscall.Flock(int(mu.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() { old.ReleaseContext(t.Context(), filepath.Join(root, "p")); close(released) }()
	for until := time.Now().Add(5 * time.Second); fdsNaming(t, muStat) < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the old Release never opened the mutex")
		}
	}
	for _, p := range files { // rm takes the bridge files with the profile
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	type acquired struct {
		ok  bool
		err error
	}
	entered, resume := make(chan struct{}), make(chan struct{})
	fresh := make(chan acquired, 1)
	go func() {
		_, ok, err := AcquireBridge(context.Background(), root, "p", "", func() (string, string, string, string, bool) {
			close(entered)
			<-resume
			return "0", "4200", "stub", filepath.Join(root, "new"), true
		})
		fresh <- acquired{ok, err}
	}()
	select {
	case <-entered:
	case got := <-fresh:
		t.Fatalf("the fresh acquire ended before its start: ok=%v err=%v", got.ok, got.err)
	case <-time.After(5 * time.Second):
		t.Fatal("the fresh acquire never reached its start")
	}
	if err := syscall.Flock(int(mu.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	releasedFirst := false
	select {
	case <-released:
		releasedFirst = true
	case <-time.After(5 * time.Second):
	}
	close(resume)
	select {
	case got := <-fresh:
		if got.err != nil || !got.ok {
			t.Fatalf("the fresh bridge must start: ok=%v err=%v", got.ok, got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the fresh acquire never finished")
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the old Release never finished")
	}
	raw, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(raw), " 4200 ") {
		t.Fatalf("the old Release removed the fresh bridge's record: %q (%v)", raw, err)
	}
	if !releasedFirst {
		t.Fatal("the old Release queued on the fresh bridge's mutex instead of finishing on the one it opened")
	}
}

// GH-837 (merge gate, c9b9a63): the same rm, but the fresh launch finishes and
// records its bridge before the old Release gets the mutex it opened. The old
// Release is still the last user of its own bridge, so it stops that one and
// removes its config; the record at the path is now the fresh bridge's, and it
// stays: a bridge left running with no record lets the next launch start a
// second one on the same auth directory (#250).
func TestAReleaseAfterAFreshBridgeRecordedKeepsThatRecord(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := BridgeFiles(root, "p")
	oldTmp, newTmp := filepath.Join(root, "old"), filepath.Join(root, "new")
	old, ok, err := AcquireBridge(context.Background(), root, "p", "", func() (string, string, string, string, bool) {
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Error(err)
		}
		return "0", "4100", "stub", oldTmp, true
	})
	if err != nil || !ok {
		t.Fatalf("the old bridge must start: ok=%v err=%v", ok, err)
	}
	mu, err := os.OpenFile(files[1], os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer mu.Close()
	var muStat syscall.Stat_t
	if err := syscall.Fstat(int(mu.Fd()), &muStat); err != nil {
		t.Fatal(err)
	}
	if n := fdsNaming(t, muStat); n != 1 {
		t.Fatalf("%s must show this test's own descriptor on the mutex and no other before Release; it shows %d", fdDir, n)
	}
	if err := syscall.Flock(int(mu.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() { old.ReleaseContext(t.Context(), filepath.Join(root, "p")); close(released) }()
	for until := time.Now().Add(5 * time.Second); fdsNaming(t, muStat) < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the old Release never opened the mutex")
		}
	}
	for _, p := range files { // rm takes the bridge files with the profile
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	fresh, ok, err := AcquireBridge(context.Background(), root, "p", "", func() (string, string, string, string, bool) {
		if err := os.MkdirAll(newTmp, 0o700); err != nil {
			t.Error(err)
		}
		return "0", "4200", "stub", newTmp, true
	})
	if err != nil || !ok {
		t.Fatalf("the fresh bridge must start and record itself: ok=%v err=%v", ok, err)
	}
	select {
	case <-released:
		t.Fatal("the old Release finished before the test unlocked the mutex it opened")
	default:
	}
	if err := syscall.Flock(int(mu.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the old Release never finished")
	}
	raw, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(raw), " 4200 ") {
		t.Fatalf("the old Release removed the fresh bridge's record: %q (%v)", raw, err)
	}
	if _, err := os.Stat(oldTmp); !os.IsNotExist(err) {
		t.Fatalf("the old Release must still stop its own bridge and remove its config: %v", err)
	}
	if _, err := os.Stat(newTmp); err != nil {
		t.Fatalf("the old Release must leave the fresh bridge's config: %v", err)
	}
	fresh.ReleaseContext(t.Context(), filepath.Join(root, "p"))
	if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
		t.Fatalf("the fresh bridge's own last Release must still remove its record: %v", err)
	}
}

// GH-837: the last session out removes the bridge record only while it names
// that session's bridge, by its TMPDIR, the one field no other bridge shares.
// Its own record goes, with or without the newline a hand-written one ends
// with; another bridge's, a half-written or an unreadable one stays.
func TestTheLastReleaseRemovesOnlyTheRecordOfItsOwnBridge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		record func(own string) string
		gone   bool
	}{
		{"its own record", func(own string) string { return "0 4100 stub " + own }, true},
		{"its own record with a newline", func(own string) string { return "0 4100 stub " + own + "\n" }, true},
		{"another bridge's record", func(own string) string {
			return "0 4300 stub " + filepath.Join(filepath.Dir(own), "ccmorph-bridge-other")
		}, false},
		{"a record naming a longer path", func(own string) string { return "0 4100 stub " + own + "-2" }, false},
		{"a half-written record", func(string) string { return "" }, false},
		{"an unreadable record", func(string) string { return "garbage" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			files := BridgeFiles(root, "p")
			own := filepath.Join(root, "Application Support", "ccmorph-bridge-own")
			a, ok, err := AcquireBridge(context.Background(), root, "p", "", func() (string, string, string, string, bool) {
				return "0", "4100", "stub", own, true
			})
			if err != nil || !ok {
				t.Fatalf("the bridge must start: ok=%v err=%v", ok, err)
			}
			want := tc.record(own)
			if err := os.WriteFile(files[0], []byte(want), 0o600); err != nil {
				t.Fatal(err)
			}
			a.ReleaseContext(t.Context(), filepath.Join(root, "p"))
			raw, err := os.ReadFile(files[0])
			if tc.gone {
				if !os.IsNotExist(err) {
					t.Fatalf("the last Release must remove its own bridge's record: %q (%v)", raw, err)
				}
				return
			}
			if err != nil || string(raw) != want {
				t.Fatalf("the last Release must keep a record that does not name its bridge: %q (%v), want %q", raw, err, want)
			}
		})
	}
}

func TestAcquireBridgeReplacesStaleAgyServe(t *testing.T) {
	const (
		idV1 = "0.6.20|1000|aaaa1111bbbb2222"
		idV2 = "0.6.21|2000|cccc3333dddd4444"
		idV3 = "0.6.22|3000|eeee5555ffff6666"
	)

	t.Run("matching core identity reuses agy-serve", func(t *testing.T) {
		root := t.TempDir()
		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV2 }
		probeAgyCore = func(string) (string, bool) { return idV2, true }
		argvOfPID = func(pid int) ([]string, bool) {
			return []string{"/opt/homebrew/Cellar/ccmorph/0.6.21/libexec/ccmorph-core", "agy-serve", "--tmp", filepath.Join(root, "tmp-1")}, true
		}

		starts := 0
		start := func() (string, string, string, string, bool) {
			starts++
			return "1001", "54314", "k1", filepath.Join(root, "tmp-1"), true
		}
		a, ok, err := AcquireBridge(context.Background(), root, "agy", "", start)
		if err != nil || !ok {
			t.Fatalf("first AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer a.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", start)
		if err != nil || !ok {
			t.Fatalf("second AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if starts != 1 || b.Port != "54314" {
			t.Fatalf("expected reuse of matching agy-serve: starts=%d port=%s", starts, b.Port)
		}
	})

	t.Run("older resident caller never downgrades or ping-pongs a newer agy-serve", func(t *testing.T) {
		root := t.TempDir()
		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV2 } // older resident caller
		probeAgyCore = func(string) (string, bool) { return idV3, true }
		argvOfPID = func(pid int) ([]string, bool) {
			return []string{"ccmorph-core", "agy-serve", "--tmp", filepath.Join(root, "tmp-v3")}, true
		}

		files := BridgeFiles(root, "agy")
		if err := os.WriteFile(files[0], []byte("1001 54314 k3 "+filepath.Join(root, "tmp-v3")), 0o600); err != nil {
			t.Fatal(err)
		}
		starts := 0
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			starts++
			return "2002", "54399", "k2", filepath.Join(root, "tmp-v2"), true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if starts != 0 || b.Port != "54314" {
			t.Fatalf("older caller must reuse newer bridge without downgrade/ping-pong: starts=%d port=%s", starts, b.Port)
		}
	})

	t.Run("healthy agy /health answers even when /v1/models is slow or fails", func(t *testing.T) {
		root := t.TempDir()
		oldTmp := filepath.Join(root, "ccmorph-bridge-fast-health")
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		oldCmd := bridgeProc(t, oldTmp)
		oldPID := strconv.Itoa(oldCmd.Process.Pid)

		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		modelsCalled := false
		probeBridge = func(string, string) bool {
			modelsCalled = true
			return false
		}
		selfCoreID = func(string) string { return idV3 }
		probeAgyCore = func(string) (string, bool) { return idV3, true }
		argvOfPID = func(pid int) ([]string, bool) {
			if pid == oldCmd.Process.Pid {
				return []string{"/opt/homebrew/Cellar/ccmorph/0.6.28/libexec/ccmorph-core", "agy-serve", "--tmp", oldTmp}, true
			}
			return origArgv(pid)
		}

		files := BridgeFiles(root, "agy")
		if err := os.WriteFile(files[0], []byte(oldPID+" 54315 k1 "+oldTmp), 0o600); err != nil {
			t.Fatal(err)
		}
		starts := 0
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			starts++
			return "2003", "54398", "k2", filepath.Join(root, "tmp-new"), true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if starts != 0 || b.Port != "54315" {
			t.Fatalf("healthy /health agy bridge was not reused: starts=%d port=%s", starts, b.Port)
		}
		if modelsCalled {
			t.Fatalf("answers() should not invoke slow /v1/models probe when /health succeeded")
		}
	})

	t.Run("transient /health probe failure never kills a healthy agy-serve", func(t *testing.T) {
		root := t.TempDir()
		oldTmp := filepath.Join(root, "ccmorph-bridge-healthy")
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		oldCmd := bridgeProc(t, oldTmp)
		oldPID := strconv.Itoa(oldCmd.Process.Pid)

		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV3 }
		probeAgyCore = func(string) (string, bool) { return "", false } // transient error / timeout
		argvOfPID = func(pid int) ([]string, bool) {
			if pid == oldCmd.Process.Pid {
				return []string{"/opt/homebrew/Cellar/ccmorph/0.6.22/libexec/ccmorph-core", "agy-serve", "--tmp", oldTmp}, true
			}
			return origArgv(pid)
		}

		files := BridgeFiles(root, "agy")
		if err := os.WriteFile(files[0], []byte(oldPID+" 54314 k1 "+oldTmp), 0o600); err != nil {
			t.Fatal(err)
		}
		starts := 0
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			starts++
			return "2002", "54399", "k2", filepath.Join(root, "tmp-new"), true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if starts != 0 || b.Port != "54314" {
			t.Fatalf("transient /health failure must reuse live bridge: starts=%d port=%s", starts, b.Port)
		}
		if proc.Probe(oldCmd.Process.Pid) != proc.Alive {
			t.Fatalf("healthy bridge pid %d must not be stopped on transient /health error", oldCmd.Process.Pid)
		}
	})

	t.Run("stale unheld agy-serve stays alive if replacement start fails, and stops only after replacement succeeds", func(t *testing.T) {
		root := t.TempDir()
		oldTmp := filepath.Join(root, "ccmorph-bridge-old")
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		oldCmd := bridgeProc(t, oldTmp)
		oldPID := strconv.Itoa(oldCmd.Process.Pid)

		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV3 }
		// Pre-fix v0.5.58 agy-serve returns HTTP 200 with no X-Ccmorph-Core header ("").
		probeAgyCore = func(port string) (string, bool) {
			if port == "54314" {
				return "", true
			}
			return idV3, true
		}
		argvOfPID = func(pid int) ([]string, bool) {
			if pid == oldCmd.Process.Pid {
				return []string{"/opt/homebrew/Cellar/ccmorph/0.5.58/libexec/ccmorph-core", "agy-serve", "--tmp", oldTmp}, true
			}
			return origArgv(pid)
		}

		files := BridgeFiles(root, "agy")
		if err := os.WriteFile(files[0], []byte(oldPID+" 54314 oldkey "+oldTmp), 0o600); err != nil {
			t.Fatal(err)
		}

		// First attempt: replacement fails to start -> old bridge must stay alive.
		if _, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			return "", "", "", "", false
		}); ok || !errors.Is(err, ErrBridgeNotStarted) {
			t.Fatalf("failed start: ok=%v err=%v", ok, err)
		}
		if proc.Probe(oldCmd.Process.Pid) != proc.Alive {
			t.Fatalf("old bridge pid %d must not be stopped before replacement succeeds", oldCmd.Process.Pid)
		}

		// Second attempt: replacement succeeds -> old bridge is stopped after record write.
		newTmp := filepath.Join(root, "ccmorph-bridge-new")
		starts := 0
		var oldAliveDuringStart bool
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			starts++
			oldAliveDuringStart = proc.Probe(oldCmd.Process.Pid) == proc.Alive
			return "2002", "54399", "newkey", newTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if !oldAliveDuringStart {
			t.Fatal("old bridge must remain running until replacement start succeeds")
		}
		if starts != 1 || b.Port != "54399" || b.PID != "2002" {
			t.Fatalf("expected fresh agy-serve replacement: starts=%d pid=%s port=%s", starts, b.PID, b.Port)
		}
		if proc.Probe(oldCmd.Process.Pid) == proc.Alive {
			t.Fatalf("stale unheld agy-serve pid %d should have been stopped after replacement succeeded", oldCmd.Process.Pid)
		}
	})

	t.Run("stale held agy-serve stays alive for active holder while new launches use fresh bridge", func(t *testing.T) {
		root := t.TempDir()
		oldTmp := filepath.Join(root, "ccmorph-bridge-old")
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		oldCmd := bridgeProc(t, oldTmp)
		oldPID := strconv.Itoa(oldCmd.Process.Pid)

		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV2 }
		probeAgyCore = func(port string) (string, bool) {
			if port == "54314" {
				return idV1, true
			}
			return idV2, true
		}
		argvOfPID = func(pid int) ([]string, bool) {
			if pid == oldCmd.Process.Pid {
				return []string{"/opt/homebrew/Cellar/ccmorph/0.6.20/libexec/ccmorph-core", "agy-serve", "--tmp", oldTmp}, true
			}
			return []string{"/opt/homebrew/Cellar/ccmorph/0.6.21/libexec/ccmorph-core", "agy-serve", "--tmp", filepath.Join(root, "ccmorph-bridge-new")}, true
		}

		// Simulate an older session still holding .agy.bridge.users.
		files := BridgeFiles(root, "agy")
		oldHolder, err := paths.OpenLockedFile(files[2], os.O_CREATE|os.O_RDWR, syscall.LOCK_SH|syscall.LOCK_NB)
		if err != nil {
			t.Fatal(err)
		}
		defer oldHolder.Close()
		if err := os.WriteFile(files[0], []byte(oldPID+" 54314 oldkey "+oldTmp), 0o600); err != nil {
			t.Fatal(err)
		}

		newTmp := filepath.Join(root, "ccmorph-bridge-new")
		starts := 0
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			starts++
			return "2002", "54399", "newkey", newTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if starts != 1 || b.Port != "54399" {
			t.Fatalf("expected fresh agy-serve on upgrade: starts=%d port=%s", starts, b.Port)
		}
		if proc.Probe(oldCmd.Process.Pid) != proc.Alive {
			t.Fatalf("held stale agy-serve pid %d must stay alive for in-flight turns", oldCmd.Process.Pid)
		}
		recorded, ok := BridgeRecordedTmp(files[0])
		if !ok || recorded != newTmp || recorded == oldTmp {
			t.Fatalf("BridgeRecordedTmp = (%q, %v), want (%q, true) superseding %q", recorded, ok, newTmp, oldTmp)
		}
		// A subsequent upgraded caller joins the new v2 bridge without starting a third.
		c, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			starts++
			return "3003", "54400", "k3", filepath.Join(root, "tmp-3"), true
		})
		if err != nil || !ok || c.Port != "54399" || starts != 1 {
			t.Fatalf("subsequent upgraded launch should reuse v2 bridge: starts=%d port=%s err=%v", starts, c.Port, err)
		}
		c.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
	})

	t.Run("cliproxyapi bridge is never treated as stale", func(t *testing.T) {
		root := t.TempDir()
		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV2 }
		probeAgyCore = func(string) (string, bool) { return "", true }
		argvOfPID = func(int) ([]string, bool) {
			return []string{"/opt/homebrew/bin/cliproxyapi", "-config", filepath.Join(root, "tmp-1", "config.yaml")}, true
		}

		starts := 0
		start := func() (string, string, string, string, bool) {
			starts++
			return "1001", "54314", "k1", filepath.Join(root, "tmp-1"), true
		}
		a, ok, err := AcquireBridge(context.Background(), root, "gpro", "", start)
		if err != nil || !ok {
			t.Fatalf("first AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer a.ReleaseContext(t.Context(), filepath.Join(root, "gpro"))
		b, ok, err := AcquireBridge(context.Background(), root, "gpro", "", start)
		if err != nil || !ok || starts != 1 {
			t.Fatalf("cliproxyapi bridge must be reused: starts=%d ok=%v err=%v", starts, ok, err)
		}
		b.ReleaseContext(t.Context(), filepath.Join(root, "gpro"))
	})

	t.Run("last v1 holder exiting after v2 holders reaps lingering v2 bridge", func(t *testing.T) {
		root := t.TempDir()
		oldTmp := filepath.Join(root, "ccmorph-bridge-v1")
		newTmp := filepath.Join(root, "ccmorph-bridge-v2")
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(newTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		oldCmd := bridgeProc(t, oldTmp)
		newCmd := bridgeProc(t, newTmp)

		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV1 }
		probeAgyCore = func(port string) (string, bool) {
			if port == "54314" {
				return idV1, true
			}
			return idV2, true
		}
		argvOfPID = func(pid int) ([]string, bool) {
			switch pid {
			case oldCmd.Process.Pid:
				return []string{"ccmorph-core", "agy-serve", "--tmp", oldTmp}, true
			case newCmd.Process.Pid:
				return []string{"ccmorph-core", "agy-serve", "--tmp", newTmp}, true
			default:
				return origArgv(pid)
			}
		}

		// Session A acquires v1.
		a, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			return strconv.Itoa(oldCmd.Process.Pid), "54314", "k1", oldTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("acquire v1: ok=%v err=%v", ok, err)
		}
		// Session B upgrades to v2 while A still holds v1.
		selfCoreID = func(string) string { return idV2 }
		b, ok, err := AcquireBridge(context.Background(), root, "agy", "", func() (string, string, string, string, bool) {
			return strconv.Itoa(newCmd.Process.Pid), "54399", "k2", newTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("acquire v2: ok=%v err=%v", ok, err)
		}
		// B exits first: v2 stays alive because A still holds .users.
		b.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if !BridgeHoldersFree(newTmp) {
			t.Fatal("v2 per-bridge .holders lock must be free after B released")
		}
		if BridgeHoldersFree(oldTmp) {
			t.Fatal("v1 per-bridge .holders lock must stay held while A is active")
		}
		// A exits last: both v1 and lingering v2 must be stopped and record removed.
		a.ReleaseContext(t.Context(), filepath.Join(root, "agy"))
		if proc.Probe(oldCmd.Process.Pid) == proc.Alive {
			t.Fatalf("v1 pid %d should have been stopped", oldCmd.Process.Pid)
		}
		if proc.Probe(newCmd.Process.Pid) == proc.Alive {
			t.Fatalf("lingering v2 pid %d should have been reaped by last releaser", newCmd.Process.Pid)
		}
		if _, err := os.Stat(BridgeFiles(root, "agy")[0]); !os.IsNotExist(err) {
			t.Fatalf("bridge record should have been removed after last releaser exited: %v", err)
		}
	})

	t.Run("deleted binary path marks live agy-serve stale even without semver increase", func(t *testing.T) {
		root := t.TempDir()
		oldTmp := filepath.Join(root, "ccmorph-bridge-deleted-bin")
		if err := os.MkdirAll(oldTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		oldCmd := bridgeProc(t, oldTmp)
		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func(string) string { return idV2 }
		// Live bridge reports newer idV3, but its Cellar binary path was deleted.
		probeAgyCore = func(string) (string, bool) { return idV3, true }
		deletedBin := filepath.Join(root, "ccmorph-core")
		argvOfPID = func(pid int) ([]string, bool) {
			if pid == oldCmd.Process.Pid {
				return []string{deletedBin, "agy-serve", "--tmp", oldTmp}, true
			}
			return origArgv(pid)
		}
		argv, ok := argvOfPID(oldCmd.Process.Pid)
		if _, stale := staleDriver(argv, ok, "54314", oldTmp, "", "", "", false, false); !stale {
			t.Fatal("live agy-serve whose binary path was removed from disk must be marked stale")
		}
	})
}

func TestBinaryIdentityChangesOnSymlinkSwapRebuildAndSameMtimeContentChange(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "core-v1")
	v2 := filepath.Join(dir, "core-v2")
	link := filepath.Join(dir, "core")
	if err := os.WriteFile(v1, []byte("v1-binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("v2-binary-longer"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	id1 := BinaryIdentity(link, "")
	if id1 == "" {
		t.Fatal("BinaryIdentity returned empty string")
	}
	// Symlink swap (Homebrew Cellar upgrade).
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v2, link); err != nil {
		t.Fatal(err)
	}
	id2 := BinaryIdentity(link, "")
	if id2 == id1 {
		t.Fatalf("symlink swap produced identical BinaryIdentity %q", id2)
	}
	// In-place same-size, preserved-mtime content replacement must still change hash.
	fi, err := os.Stat(v2)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v2, []byte("V2-BINARY-LONGER"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(v2, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	id3 := BinaryIdentity(link, "")
	if id3 == id2 {
		t.Fatalf("same-size preserved-mtime rebuild produced identical BinaryIdentity %q", id3)
	}
}

// TestBinaryFileVersionReadsInstalledRelease: the release installed on disk
// is read from the binary itself, not stamped by the caller (GH-2209
// — BinaryIdentity stamps the caller-supplied version, not the file's own).
func TestBinaryFileVersionReadsInstalledRelease(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "ccmorph")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(bin, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// ccmorph answers `--version` as "ccmorph <version>" (cli/main.go).
	write("#!/bin/sh\necho \"ccmorph 1.2.3\"\n")
	if got := BinaryFileVersion(bin); got != "1.2.3" {
		t.Fatalf("BinaryFileVersion of a 1.2.3 binary = %q, want 1.2.3", got)
	}
	write("#!/bin/sh\necho \"ccmorph v2.10.4-beta.1\"\n")
	if got := BinaryFileVersion(bin); got != "2.10.4" {
		t.Fatalf("BinaryFileVersion of a prerelease binary = %q, want 2.10.4", got)
	}
	write("#!/bin/sh\necho \"not a version\"\n")
	if got := BinaryFileVersion(bin); got != "" {
		t.Fatalf("an answer naming no release must read as unknown, got %q", got)
	}
	write("this is not an executable")
	if got := BinaryFileVersion(bin); got != "" {
		t.Fatalf("a file that cannot answer --version must read as unknown, got %q", got)
	}
	if got := BinaryFileVersion(""); got != "" {
		t.Fatalf("empty path must read as unknown, got %q", got)
	}
}

// TestOnDiskBinaryOutdated orders the on-disk binary against the running
// daemon's captured identity by the release the on-disk binary REPORTS (read
// via its own `--version` answer, so the comparison sees a real release
// upgrade instead of only mtimes), then mtime within one release — the order
// IsCoreIdentityOlder prescribes. The running identity is "0.6.73" captured
// at atStart; each case installs a different release at a different mtime.
func TestOnDiskBinaryOutdated(t *testing.T) {
	dir := t.TempDir()
	atStart := time.Now().Add(-time.Hour)
	runningID := fmt.Sprintf("0.6.73|%d|cafe2468", atStart.UnixNano())
	// install writes an executable answering `--version` with ver, stamped at
	// fileMtime, and returns its path — the on-disk binary under test.
	install := func(t *testing.T, ver string, fileMtime time.Time) string {
		t.Helper()
		bin := filepath.Join(t.TempDir(), "ccmorph")
		script := "#!/bin/sh\necho \"ccmorph " + ver + "\"\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(bin, fileMtime, fileMtime); err != nil {
			t.Fatal(err)
		}
		return bin
	}
	stale := func(t *testing.T, bin string) bool {
		t.Helper()
		return OnDiskBinaryOutdated(runningID, bin, BinaryFileVersion)
	}

	t.Run("same release on disk", func(t *testing.T) {
		if stale(t, install(t, "0.6.73", atStart)) {
			t.Error("an unreplaced binary must not be outdated")
		}
	})
	t.Run("newer release, mtime preserved", func(t *testing.T) {
		// The upgrade tarball/rsync kept the mtime: a stamp that only knows
		// the RUNNING version sees "same version, same mtime" and says no —
		// reading the release off the file says yes (GH-2209 refusal).
		if !stale(t, install(t, "0.6.74", atStart)) {
			t.Error("a release upgrade must be outdated even when its mtime did not move")
		}
	})
	t.Run("newer release, older mtime", func(t *testing.T) {
		if !stale(t, install(t, "0.7.0", atStart.Add(-time.Hour))) {
			t.Error("release order takes priority: a newer release is outdated regardless of mtime")
		}
	})
	t.Run("older release, newer mtime", func(t *testing.T) {
		// A downgrade written after start: mtime alone would call this newer;
		// the order gives the release priority (GH-2209 refusal).
		if stale(t, install(t, "0.6.72", atStart.Add(time.Hour))) {
			t.Error("an older release on disk is not outdated, whatever its mtime says")
		}
	})
	t.Run("same release rebuilt newer", func(t *testing.T) {
		if !stale(t, install(t, "0.6.73", atStart.Add(time.Hour))) {
			t.Error("a same-release rebuild written after start orders newer by mtime")
		}
	})

	// When the file cannot name its release the only witness left is mtime,
	// and the fallback stamps the file with THIS process's version — so these
	// cases run the daemon's identity at this process's own stamp.
	stamp := BinaryIdentity(filepath.Join(dir, "absent-so-far"), "")
	sv, _, ok := parseCoreIdentity(stamp)
	if !ok {
		t.Fatalf("BinaryIdentity stamp %q is unparsable", stamp)
	}
	stampID := fmt.Sprintf("%d.%d.%d|%d|cafe2468", sv[0], sv[1], sv[2], atStart.UnixNano())

	t.Run("release unreadable, file written after start", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "ccmorph")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(bin, atStart.Add(time.Hour), atStart.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if !OnDiskBinaryOutdated(stampID, bin, BinaryFileVersion) {
			t.Error("with no release readable, a file rewritten after start is the only evidence and reads newer")
		}
	})
	t.Run("release unreadable, mtime preserved", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "ccmorph")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(bin, atStart, atStart); err != nil {
			t.Fatal(err)
		}
		// The strict order never calls same-version same-mtime newer (see
		// TestIsCoreIdentityOlderStrictOrdering), so staleness follows it.
		if OnDiskBinaryOutdated(stampID, bin, BinaryFileVersion) {
			t.Error("a preserved-mtime swap with no readable release does not order strictly newer")
		}
	})
	t.Run("missing path", func(t *testing.T) {
		if OnDiskBinaryOutdated(runningID, filepath.Join(dir, "gone"), BinaryFileVersion) {
			t.Error("a missing file is not a newer binary")
		}
	})
	t.Run("empty or unparsable identity", func(t *testing.T) {
		bin := install(t, "0.6.74", atStart)
		if OnDiskBinaryOutdated("", bin, BinaryFileVersion) || OnDiskBinaryOutdated(runningID, "", BinaryFileVersion) {
			t.Error("empty inputs must not be outdated")
		}
		if OnDiskBinaryOutdated("legacy-identity", bin, BinaryFileVersion) {
			t.Error("an unparsable identity must not be outdated")
		}
	})
	t.Run("nil version reader falls back to mtime only", func(t *testing.T) {
		// Without a release reader the stamped comparison cannot see the
		// 0.6.74 script (the stamp carries this process's version) — it sees
		// this process's version at the file's mtime, equal here.
		bin := install(t, "0.6.74", atStart)
		if OnDiskBinaryOutdated(stampID, bin, nil) {
			t.Error("with no release reader and an unmoved mtime the file must not read newer")
		}
	})
}

func TestIsCoreIdentityOlderStrictOrdering(t *testing.T) {
	cases := []struct {
		name      string
		got, want string
		older     bool
	}{
		{"legacy empty header", "", "0.6.22|1000|abcd", true},
		{"unversioned v0.6.21 hash", "a1b2c3d4e5f60718", "0.6.22|1000|abcd", true},
		{"same identity", "0.6.22|1000|abcd", "0.6.22|1000|abcd", false},
		{"semver upgrade", "0.6.21|9999|aaaa", "0.6.22|1000|bbbb", true},
		{"semver downgrade blocked", "0.6.22|1000|bbbb", "0.6.21|9999|aaaa", false},
		{"same semver newer mtime rebuild", "0.6.22|1000|aaaa", "0.6.22|2000|bbbb", true},
		{"same semver older mtime blocked", "0.6.22|2000|bbbb", "0.6.22|1000|aaaa", false},
		{"same semver same mtime different hash blocked", "0.6.22|1000|aaaa", "0.6.22|1000|bbbb", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCoreIdentityOlder(tc.got, tc.want); got != tc.older {
				t.Fatalf("IsCoreIdentityOlder(%q, %q) = %v, want %v", tc.got, tc.want, got, tc.older)
			}
			// Strict partial order: antisymmetric for every pair.
			if tc.older && IsCoreIdentityOlder(tc.want, tc.got) {
				t.Fatalf("ping-pong cycle detected between %q and %q", tc.got, tc.want)
			}
		})
	}
}
