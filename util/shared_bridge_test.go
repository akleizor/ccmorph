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
	t.Cleanup(func() { probeBridge = listsModel })
}

// Two sessions of one provider profile share one bridge; the last one out stops it (#250).
// The bridge is a sleep process plus an in-process listing: bridgeStart has its own test.
//
// Same check as on main (util/shared_bridge_test.go:17 there): one start for two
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
			a, ok1, err1 := AcquireBridge(root, "p", start)
			b, ok2, err2 := AcquireBridge(root, "p", start)
			if !ok1 || !ok2 || err1 != nil || err2 != nil || starts != 1 || a.PID != b.PID {
				t.Fatalf("want one bridge for two sessions: ok=%v,%v err=%v,%v starts=%d", ok1, ok2, err1, err2, starts)
			}
			pid, _ := strconv.Atoi(a.PID)
			a.Release(auth)
			if syscall.Kill(pid, 0) != nil {
				t.Fatal("the bridge must keep running while a session still uses it")
			}
			b.Release(auth)
			if !waitGone(pid, 3e9) {
				t.Fatal("the last session out must stop the bridge")
			}
			if _, err := os.Stat(filepath.Join(root, ".p.bridge")); err == nil {
				t.Fatal("the handle must be removed with the bridge")
			}
			c, _, _ := AcquireBridge(root, "p", start)
			defer c.Release(auth)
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
	orig := sysctlTable
	walks := 0
	sysctlTable = func() (map[int]psRow, bool) { walks++; return orig() }
	t.Cleanup(func() { sysctlTable = orig })

	if alive, _, _, _, _ := probeLiveBridge("", strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, false); alive {
		t.Fatal("a bridge that never answers must not read as serving")
	}
	if probes != bridgeProbeTries {
		t.Fatalf("the read must see the bounded retry run: %d probes, want %d", probes, bridgeProbeTries)
	}
	if walks != 0 {
		t.Fatalf("one probe of one pid walked the whole process table %d times, want 0", walks)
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
	a, ok, err := AcquireBridge(root, "p", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	stubProbe(t, func(port, key string) bool { return false }) // the bridge goes quiet
	b, ok2, err2 := AcquireBridge(root, "p", start)
	if !ok2 || err2 != nil || starts != 1 || b.PID != a.PID {
		t.Fatalf("a slow bridge another session holds must be joined: ok=%v err=%v starts=%d pid=%s/%s", ok2, err2, starts, a.PID, b.PID)
	}
	pid, _ := strconv.Atoi(a.PID)
	a.Release(auth)
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the slow bridge must keep running while a session still uses it")
	}
	b.Release(auth)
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
	a, ok, err := AcquireBridge(root, "p", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	old, _ := strconv.Atoi(a.PID)
	a.users.Close() // the first session ends without Release
	a.users = nil
	probes := 0
	stubProbe(t, func(port, key string) bool { probes++; return false })
	b, ok2, err2 := AcquireBridge(root, "p", start)
	if !ok2 || err2 != nil || starts != 2 || b.PID == a.PID {
		t.Fatalf("a dead bridge nobody holds must be replaced: ok=%v err=%v starts=%d", ok2, err2, starts)
	}
	if !waitGone(old, 3e9) {
		t.Fatal("the unanswering bridge must be stopped once no session holds it")
	}
	if probes != bridgeProbeTries {
		t.Fatalf("want %d bounded probe tries, got %d", bridgeProbeTries, probes)
	}
	b.Release(auth)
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
	a, ok, err := AcquireBridge(root, "p", start)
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
	a.Release(auth)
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
			a, ok, err := AcquireBridge(root, "p", start)
			if !ok || err != nil {
				t.Fatalf("first launch: ok=%v err=%v", ok, err)
			}
			pid, _ := strconv.Atoi(a.PID)
			// The bridge runs; the table now answers nothing for its PID.
			orig := argvOfPID
			argvOfPID = func(int) ([]string, bool) { return tc.read(pid) }
			t.Cleanup(func() { argvOfPID = orig })
			a.Release(auth)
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
			b, ok, err := AcquireBridge(root, "p", start)
			if !ok || err != nil || starts != 1 || b.PID != a.PID {
				t.Fatalf("the next launch must join the live bridge: ok=%v err=%v starts=%d pid=%s/%s", ok, err, starts, a.PID, b.PID)
			}
			b.Release(auth)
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
	a, ok, err := AcquireBridge(root, "p", start)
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
	a.Release(auth)
	if _, err := os.Stat(filepath.Join(root, ".p.bridge")); err == nil {
		t.Fatal("a dead bridge's record must not outlive it")
	}
	if _, err := os.Stat(a.TmpDir); err == nil {
		t.Fatal("a dead bridge's config dir must not outlive it")
	}
}

// AcquireBridge creates a missing root directory (0700) so an agy-only state
// home that never ran cliproxyapi's providerLogin can start its bridge (#1238).
func TestAcquireBridgeCreatesMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "auth")
	stubProbe(t, func(port, key string) bool { return port == "4100" && key == "k" })
	start := func() (pid, port, key, tmp string, ok bool) {
		tmp = filepath.Join(root, "ccmorph-bridge-1")
		cmd := bridgeProc(t, tmp)
		return strconv.Itoa(cmd.Process.Pid), "4100", "k", tmp, true
	}
	b, ok, err := AcquireBridge(root, "agyprof", start)
	if !ok || err != nil {
		t.Fatalf("AcquireBridge with missing root %s: ok=%v err=%v", root, ok, err)
	}
	t.Cleanup(func() { b.Release(filepath.Join(root, "agyprof")) })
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
		RetireRoute(auth, strconv.Itoa(other.Process.Pid), tmp, "")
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
		RetireRoute("", strconv.Itoa(other.Process.Pid), tmp, "")
		if syscall.Kill(other.Process.Pid, 0) != nil {
			t.Fatal("retirement must never signal a PID that does not run this bridge")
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
		RetireRoute(auth, strconv.Itoa(gone.Process.Pid), tmp, "")
		if _, err := os.Stat(record); err == nil {
			t.Fatal("a dead bridge's record must not outlive it")
		}
		if _, err := os.Stat(tmp); err == nil {
			t.Fatal("a dead bridge's config dir must not outlive it")
		}
	})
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
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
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
	users := BridgeFiles(t.TempDir(), "p")[2]
	f, err := lockFile(users, syscall.LOCK_EX)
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
	users := BridgeFiles(t.TempDir(), "p")[2]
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
	users := BridgeFiles(t.TempDir(), "p")[2]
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
	a, ok, err := AcquireBridge(root, "p", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	for _, p := range BridgeFiles(root, "p") {
		if os.Remove(p) != nil {
			t.Fatalf("rm removes %s", p)
		}
	}
	a.Release(auth)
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
		return strconv.Itoa(started), "4100", "k", tmp, true
	}
	// The handle path is a non-empty directory, so reading and writing it fail.
	if err := os.MkdirAll(filepath.Join(root, ".p.bridge", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, ok, err := AcquireBridge(root, "p", start)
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
	a, ok, err := AcquireBridge(root, "p", start)
	if !ok || err != nil {
		t.Fatalf("first launch: ok=%v err=%v", ok, err)
	}
	pid, _ := strconv.Atoi(a.PID)
	if os.WriteFile(filepath.Join(root, ".p.bridge"), []byte("garbage"), 0o600) != nil {
		t.Fatal("could not write the garbage handle")
	}
	_, ok2, err2 := AcquireBridge(root, "p", start)
	if ok2 || err2 == nil || err2 == ErrBridgeNotStarted {
		t.Fatalf("an unreadable record while held must be refused: ok=%v err=%v", ok2, err2)
	}
	if starts != 1 {
		t.Fatalf("no second bridge may start: starts=%d", starts)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the bridge another session holds must keep running")
	}
	a.Release(auth)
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
	entries, err := os.ReadDir(fdDir)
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
	old, ok, err := AcquireBridge(root, "p", func() (string, string, string, string, bool) {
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
	go func() { old.Release(filepath.Join(root, "p")); close(released) }()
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
		_, ok, err := AcquireBridge(root, "p", func() (string, string, string, string, bool) {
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
	old, ok, err := AcquireBridge(root, "p", func() (string, string, string, string, bool) {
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
	go func() { old.Release(filepath.Join(root, "p")); close(released) }()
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
	fresh, ok, err := AcquireBridge(root, "p", func() (string, string, string, string, bool) {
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
	fresh.Release(filepath.Join(root, "p"))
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
			a, ok, err := AcquireBridge(root, "p", func() (string, string, string, string, bool) {
				return "0", "4100", "stub", own, true
			})
			if err != nil || !ok {
				t.Fatalf("the bridge must start: ok=%v err=%v", ok, err)
			}
			want := tc.record(own)
			if err := os.WriteFile(files[0], []byte(want), 0o600); err != nil {
				t.Fatal(err)
			}
			a.Release(filepath.Join(root, "p"))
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
		selfCoreID = func() string { return idV2 }
		probeAgyCore = func(string) (string, bool) { return idV2, true }
		argvOfPID = func(pid int) ([]string, bool) {
			return []string{"/opt/homebrew/Cellar/ccmorph/0.6.21/libexec/ccmorph-core", "agy-serve", "--tmp", filepath.Join(root, "tmp-1")}, true
		}

		starts := 0
		start := func() (string, string, string, string, bool) {
			starts++
			return "1001", "54314", "k1", filepath.Join(root, "tmp-1"), true
		}
		a, ok, err := AcquireBridge(root, "agy", start)
		if err != nil || !ok {
			t.Fatalf("first AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer a.Release(filepath.Join(root, "agy"))
		b, ok, err := AcquireBridge(root, "agy", start)
		if err != nil || !ok {
			t.Fatalf("second AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.Release(filepath.Join(root, "agy"))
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
		selfCoreID = func() string { return idV2 } // older resident caller
		probeAgyCore = func(string) (string, bool) { return idV3, true }
		argvOfPID = func(pid int) ([]string, bool) {
			return []string{"ccmorph-core", "agy-serve", "--tmp", filepath.Join(root, "tmp-v3")}, true
		}

		files := BridgeFiles(root, "agy")
		if err := os.WriteFile(files[0], []byte("1001 54314 k3 "+filepath.Join(root, "tmp-v3")), 0o600); err != nil {
			t.Fatal(err)
		}
		starts := 0
		b, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			starts++
			return "2002", "54399", "k2", filepath.Join(root, "tmp-v2"), true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.Release(filepath.Join(root, "agy"))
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
		selfCoreID = func() string { return idV3 }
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
		b, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			starts++
			return "2003", "54398", "k2", filepath.Join(root, "tmp-new"), true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.Release(filepath.Join(root, "agy"))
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
		selfCoreID = func() string { return idV3 }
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
		b, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			starts++
			return "2002", "54399", "k2", filepath.Join(root, "tmp-new"), true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.Release(filepath.Join(root, "agy"))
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
		selfCoreID = func() string { return idV3 }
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
		if _, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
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
		b, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			starts++
			oldAliveDuringStart = proc.Probe(oldCmd.Process.Pid) == proc.Alive
			return "2002", "54399", "newkey", newTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.Release(filepath.Join(root, "agy"))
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
		selfCoreID = func() string { return idV2 }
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
		oldHolder, err := lockFile(files[2], syscall.LOCK_SH)
		if err != nil {
			t.Fatal(err)
		}
		defer oldHolder.Close()
		if err := os.WriteFile(files[0], []byte(oldPID+" 54314 oldkey "+oldTmp), 0o600); err != nil {
			t.Fatal(err)
		}

		newTmp := filepath.Join(root, "ccmorph-bridge-new")
		starts := 0
		b, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			starts++
			return "2002", "54399", "newkey", newTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer b.Release(filepath.Join(root, "agy"))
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
		c, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			starts++
			return "3003", "54400", "k3", filepath.Join(root, "tmp-3"), true
		})
		if err != nil || !ok || c.Port != "54399" || starts != 1 {
			t.Fatalf("subsequent upgraded launch should reuse v2 bridge: starts=%d port=%s err=%v", starts, c.Port, err)
		}
		c.Release(filepath.Join(root, "agy"))
	})

	t.Run("cliproxyapi bridge is never treated as stale", func(t *testing.T) {
		root := t.TempDir()
		origProbe, origCore, origSelf, origArgv := probeBridge, probeAgyCore, selfCoreID, argvOfPID
		t.Cleanup(func() {
			probeBridge, probeAgyCore, selfCoreID, argvOfPID = origProbe, origCore, origSelf, origArgv
		})
		probeBridge = func(string, string) bool { return true }
		selfCoreID = func() string { return idV2 }
		probeAgyCore = func(string) (string, bool) { return "", true }
		argvOfPID = func(int) ([]string, bool) {
			return []string{"/opt/homebrew/bin/cliproxyapi", "-config", filepath.Join(root, "tmp-1", "config.yaml")}, true
		}

		starts := 0
		start := func() (string, string, string, string, bool) {
			starts++
			return "1001", "54314", "k1", filepath.Join(root, "tmp-1"), true
		}
		a, ok, err := AcquireBridge(root, "gpro", start)
		if err != nil || !ok {
			t.Fatalf("first AcquireBridge: ok=%v err=%v", ok, err)
		}
		defer a.Release(filepath.Join(root, "gpro"))
		b, ok, err := AcquireBridge(root, "gpro", start)
		if err != nil || !ok || starts != 1 {
			t.Fatalf("cliproxyapi bridge must be reused: starts=%d ok=%v err=%v", starts, ok, err)
		}
		b.Release(filepath.Join(root, "gpro"))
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
		selfCoreID = func() string { return idV1 }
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
		a, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			return strconv.Itoa(oldCmd.Process.Pid), "54314", "k1", oldTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("acquire v1: ok=%v err=%v", ok, err)
		}
		// Session B upgrades to v2 while A still holds v1.
		selfCoreID = func() string { return idV2 }
		b, ok, err := AcquireBridge(root, "agy", func() (string, string, string, string, bool) {
			return strconv.Itoa(newCmd.Process.Pid), "54399", "k2", newTmp, true
		})
		if err != nil || !ok {
			t.Fatalf("acquire v2: ok=%v err=%v", ok, err)
		}
		// B exits first: v2 stays alive because A still holds .users.
		b.Release(filepath.Join(root, "agy"))
		if !BridgeHoldersFree(newTmp) {
			t.Fatal("v2 per-bridge .holders lock must be free after B released")
		}
		if BridgeHoldersFree(oldTmp) {
			t.Fatal("v1 per-bridge .holders lock must stay held while A is active")
		}
		// A exits last: both v1 and lingering v2 must be stopped and record removed.
		a.Release(filepath.Join(root, "agy"))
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
		selfCoreID = func() string { return idV2 }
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
		if _, stale := staleDriver(argv, ok, "54314", oldTmp, "", "", false, false); !stale {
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
	id1 := BinaryIdentity(link)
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
	id2 := BinaryIdentity(link)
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
	id3 := BinaryIdentity(link)
	if id3 == id2 {
		t.Fatalf("same-size preserved-mtime rebuild produced identical BinaryIdentity %q", id3)
	}
}

// TestBinaryFileVersionReadsInstalledRelease: the release installed on disk
// is read from the binary itself, not stamped by the reading process (GH-2209
// — BinaryIdentity can only ever stamp the running process's version).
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
	stamp := BinaryIdentity(filepath.Join(dir, "absent-so-far"))
	sv, _, _, ok := parseCoreIdentity(stamp)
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
