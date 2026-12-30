package rc

import (
	"bytes"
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

	"github.com/akleizor/ccmorph/agentproxy"
)

// routeWriteSignal publishes a test signal atomically so a polling reader never
// sees a half-written file.
func routeWriteSignal(path, text string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// routeExecPostArg marks the re-executed image that may publish the post-exec
// readiness signal. The pre-exec image only writes it after syscall.Exec has
// replaced the process image with this mode.
const routeExecPostArg = "_route_exec_post"

// maybeRunRouteExecOwner turns the compiled test binary into the owner process
// for TestRouteLifetimeOwnerBindingSurvivesExec: the pre-exec image announces
// readiness, waits for the test's go file, then execs itself in post-exec mode.
// Only the post-exec image announces post-exec readiness and execs
// /bin/sleep 300 (preserving PID and kernel start token).
func maybeRunRouteExecOwner() {
	if os.Getenv("ROUTE_EXEC_OWNER") != "1" {
		return
	}
	pre := os.Getenv("ROUTE_EXEC_PRE_FILE")
	goFile := os.Getenv("ROUTE_EXEC_GO_FILE")
	post := os.Getenv("ROUTE_EXEC_POST_FILE")
	if pre == "" || goFile == "" || post == "" {
		fmt.Fprintln(os.Stderr, "ROUTE_EXEC_PRE_FILE, ROUTE_EXEC_GO_FILE and ROUTE_EXEC_POST_FILE are required")
		os.Exit(2)
	}
	if len(os.Args) == 1 && os.Args[0] == routeExecPostArg {
		if err := routeWriteSignal(post, "post "+os.Args[0]+"\n"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := syscall.Exec("/bin/sleep", []string{"sleep", "300"}, os.Environ()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err := routeWriteSignal(pre, "pre\n"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for {
		if _, err := os.Stat(goFile); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	if err := syscall.Exec(exe, []string{routeExecPostArg}, os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// maybeRunFakeRouteCore lets a copied test binary act as the fake core for the
// detached route watcher's `util rc-proc-started <pid>` identity checks and
// final `exec -a ccmorph <core> _route_stop <handle>` call. Fixture runs set
// ROUTE_START_FILE for the token and record poll/stop events in ROUTE_POLL_FILE
// and ROUTE_STOP_FILE, avoiding /bin/sh per poll and FIFO signal races.
func maybeRunFakeRouteCore() {
	if len(os.Args) == 5 && os.Args[1] == "--internal" && os.Args[2] == "util" && os.Args[3] == "rc-proc-started" {
		var output string
		if startFile := os.Getenv("ROUTE_START_FILE"); startFile != "" {
			data, err := os.ReadFile(startFile)
			if err != nil {
				os.Exit(1)
			}
			output = string(data)
		} else {
			pid, err := strconv.Atoi(os.Args[4])
			if err != nil {
				os.Exit(2)
			}
			started, ok := agentproxy.ProcStarted(pid)
			if !ok {
				os.Exit(1)
			}
			output = started + "\n"
		}
		// Publish the poll after reading the start token so a test that observes
		// poll and updates ROUTE_START_FILE cannot race the token read.
		if pollFile := os.Getenv("ROUTE_POLL_FILE"); pollFile != "" {
			if err := routeWriteSignal(pollFile, "poll\n"); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
		if _, err := fmt.Fprint(os.Stdout, output); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) == 3 && os.Args[1] == "_route_stop" {
		if stopFile := os.Getenv("ROUTE_STOP_FILE"); stopFile != "" {
			if err := routeWriteSignal(stopFile, "_route_stop\n"+os.Args[2]+"\n"); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		}
		f, err := os.OpenFile(os.Args[2], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = fmt.Fprintf(f, "argv0=%s\narg1=%s\narg2=%s\n", os.Args[0], os.Args[1], os.Args[2])
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// TestMain lets a copied test binary act as the fake core for the detached
// route watcher's `util rc-proc-started <pid>` identity checks and final
// `exec -a ccmorph <core> _route_stop <handle>` call. Ordinary test runs never
// have these argv shapes.
func TestMain(m *testing.M) {
	maybeRunRouteExecOwner()
	maybeRunFakeRouteCore()
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Exit(m.Run())
}

func routeCoreCopy(t *testing.T) string {
	t.Helper()
	core := filepath.Join(t.TempDir(), "ccmorph")
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	if os.Link(exe, core) == nil {
		return core
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(core, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	return core
}

func routeWaitFile(t *testing.T, path string, timeout time.Duration) []byte {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			return data
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const routeWatchTestPATH = "/usr/bin:/bin"

type routeSignal struct {
	path string
}

func newRouteSignal(t *testing.T, name string) *routeSignal {
	t.Helper()
	return &routeSignal{path: filepath.Join(t.TempDir(), name)}
}

func (s *routeSignal) wait(t *testing.T) string {
	t.Helper()
	return string(routeWaitFile(t, s.path, 5*time.Second))
}

func (s *routeSignal) none(t *testing.T) {
	t.Helper()
	if data, err := os.ReadFile(s.path); err == nil {
		t.Fatalf("unexpected signal %q at %s", data, s.path)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read signal %s: %v", s.path, err)
	}
}

type routeWatchFixture struct {
	core      string
	poll      *routeSignal
	stop      *routeSignal
	startFile string
}

func newRouteWatchFixture(t *testing.T, initialStart string) *routeWatchFixture {
	t.Helper()
	poll := newRouteSignal(t, "poll.signal")
	stop := newRouteSignal(t, "stop.signal")
	startFile := filepath.Join(t.TempDir(), "start-token")
	if initialStart != "" {
		if err := os.WriteFile(startFile, []byte(initialStart+"\n"), 0o600); err != nil {
			t.Fatalf("write start token: %v", err)
		}
	}
	return &routeWatchFixture{
		core:      routeCoreCopy(t),
		poll:      poll,
		stop:      stop,
		startFile: startFile,
	}
}

func (f *routeWatchFixture) setStartToken(t *testing.T, token string) {
	t.Helper()
	tmp := f.startFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write temp start token: %v", err)
	}
	if err := os.Rename(tmp, f.startFile); err != nil {
		t.Fatalf("rename start token: %v", err)
	}
}

func (f *routeWatchFixture) env() []string {
	return []string{
		"PATH=" + routeWatchTestPATH,
		"ROUTE_POLL_FILE=" + f.poll.path,
		"ROUTE_STOP_FILE=" + f.stop.path,
		"ROUTE_START_FILE=" + f.startFile,
	}
}

type routeTestOwner struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func startRouteOwner(t *testing.T) *routeTestOwner {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start owner sleep: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	owner := &routeTestOwner{cmd: cmd, done: done}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return owner
}

func (o *routeTestOwner) killAndWait(t *testing.T) {
	t.Helper()
	_ = o.cmd.Process.Kill()
	select {
	case <-o.done:
	case <-time.After(5 * time.Second):
		t.Fatal("route owner did not exit after kill")
	}
}

func TestRouteLifetimeOwnerBinding(t *testing.T) {
	owner := startRouteOwner(t)
	started, ok := agentproxy.ProcStarted(owner.cmd.Process.Pid)
	if !ok {
		t.Fatalf("ProcStarted(%d) returned !ok", owner.cmd.Process.Pid)
	}
	fx := newRouteWatchFixture(t, started)
	handle := "provider|4242|/tmp/route|/auth|holder"
	watcher := &RouteWatcher{
		CorePath:     fx.core,
		PollInterval: 10 * time.Millisecond,
		Env:          fx.env(),
	}
	if err := watcher.Retire(owner.cmd.Process.Pid, handle); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if got := fx.poll.wait(t); strings.TrimSpace(got) != "poll" {
		t.Fatalf("watcher poll signal = %q, want poll", got)
	}
	fx.stop.none(t)
	owner.killAndWait(t)
	got := fx.stop.wait(t)
	want := "_route_stop\n" + handle + "\n"
	if got != want {
		t.Fatalf("route stop invocation = %q, want %q", got, want)
	}
}

func TestRouteLifetimeOwnerBindingRetriesUnavailableToken(t *testing.T) {
	for _, tc := range []struct {
		name        string
		missingCore bool
	}{
		{"audit-34-r3-missing-core", true},
		{"audit-34-r3-token-read-failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const started = "live-owner"
			owner := startRouteOwner(t)
			fx := newRouteWatchFixture(t, "") // The fake core exits 1 until the token appears.
			core := fx.core
			if tc.missingCore {
				core += ".upgrade"
			}
			// Observe the sleep after an unsuccessful probe before restoring the
			// core/token; without this barrier the first probe could win the race.
			sleeping := newRouteSignal(t, "sleeping")
			tools := t.TempDir()
			launcherWriteFile(t, filepath.Join(tools, "sleep"), `#!/bin/sh
printf 'sleep\n' > "$ROUTE_SLEEP_FILE"
exec /bin/sleep "$@"
`, 0o700)
			watcher := &RouteWatcher{
				CorePath:     core,
				OwnerStarted: started,
				PollInterval: 10 * time.Millisecond,
				Env: append(fx.env()[1:], "PATH="+tools+":"+routeWatchTestPATH,
					"ROUTE_SLEEP_FILE="+sleeping.path),
			}
			const handle = "provider|4242|/tmp/route|/auth|retry"
			if err := watcher.Retire(owner.cmd.Process.Pid, handle); err != nil {
				t.Fatalf("Retire: %v", err)
			}
			sleeping.wait(t)
			fx.stop.none(t)
			fx.setStartToken(t, started)
			if tc.missingCore {
				if err := os.Rename(fx.core, core); err != nil {
					t.Fatal(err)
				}
			}
			fx.poll.wait(t)
			fx.stop.none(t)
			owner.killAndWait(t)
			if got, want := fx.stop.wait(t), "_route_stop\n"+handle+"\n"; got != want {
				t.Fatalf("route stop invocation = %q, want %q", got, want)
			}
		})
	}
}

func TestRouteLifetimeOwnerBindingPIDReuse(t *testing.T) {
	owner := startRouteOwner(t)
	originalToken := "owner-start-1"
	reusedToken := "reused-start-2"
	fx := newRouteWatchFixture(t, originalToken)
	handle := "provider|4343|/tmp/route|/auth|reuse"
	watcher := &RouteWatcher{
		CorePath:     fx.core,
		PollInterval: 10 * time.Millisecond,
		Env:          fx.env(),
		ProcStarted: func(pid int) (string, bool) {
			if pid != owner.cmd.Process.Pid {
				t.Errorf("ProcStarted called for pid %d, want %d", pid, owner.cmd.Process.Pid)
			}
			return originalToken, true
		},
	}
	if err := watcher.Retire(owner.cmd.Process.Pid, handle); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if got := fx.poll.wait(t); strings.TrimSpace(got) != "poll" {
		t.Fatalf("watcher poll signal = %q, want poll", got)
	}
	fx.stop.none(t)
	// Keep the numeric PID alive (`kill -0` still succeeds) while changing the
	// reported kernel start token as happens when a new process reuses the PID.
	fx.setStartToken(t, reusedToken)
	got := fx.stop.wait(t)
	want := "_route_stop\n" + handle + "\n"
	if got != want {
		t.Fatalf("route stop invocation on PID reuse = %q, want %q", got, want)
	}
	if err := owner.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("audit-34-r3: cleanup did not occur while the reused PID was live: %v", err)
	}
}

func TestRouteLifetimeOwnerBindingPreRecordedMismatch(t *testing.T) {
	owner := startRouteOwner(t)
	core := routeCoreCopy(t)
	handle := filepath.Join(t.TempDir(), "stop-mismatch.log")
	// Pass a pre-recorded start token that does not match the live process
	// currently holding owner.cmd.Process.Pid (simulating PID reuse prior to
	// RetireRouteWithStart). Cleanup must run immediately without waiting for
	// the unrelated process to exit.
	if err := RetireRouteWithStart(core, owner.cmd.Process.Pid, "stale-owner-start", handle); err != nil {
		t.Fatalf("RetireRouteWithStart: %v", err)
	}
	content := string(routeWaitFile(t, handle, 5*time.Second))
	want := fmt.Sprintf("argv0=ccmorph\narg1=_route_stop\narg2=%s\n", handle)
	if content != want {
		t.Fatalf("route stop invocation = %q, want %q", content, want)
	}
}

func TestRouteLifetimeOwnerBindingSurvivesExec(t *testing.T) {
	core := routeCoreCopy(t)
	execReady := newRouteSignal(t, "pre-exec.signal")
	afterExec := newRouteSignal(t, "post-exec.signal")
	goFlag := filepath.Join(t.TempDir(), "go-exec")
	// Owner starts as the compiled test binary, announces readiness so the
	// watcher binds to its real kernel start token, waits for the go file, then
	// execs itself in post-exec mode to announce post-exec readiness before
	// execing /bin/sleep 300. execve preserves both PID and start token, so the
	// route must stay open until it exits.
	cmd := exec.Command(fakeAdapterExe(t))
	cmd.Env = append(os.Environ(),
		"ROUTE_EXEC_OWNER=1",
		"ROUTE_EXEC_PRE_FILE="+execReady.path,
		"ROUTE_EXEC_GO_FILE="+goFlag,
		"ROUTE_EXEC_POST_FILE="+afterExec.path,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start exec owner: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	if got := strings.TrimSpace(execReady.wait(t)); got != "pre" {
		t.Fatalf("pre-exec signal = %q, want pre", got)
	}
	handle := filepath.Join(t.TempDir(), "stop-exec.log")
	watcher := &RouteWatcher{
		CorePath:     core,
		PollInterval: 10 * time.Millisecond,
	}
	if err := watcher.Retire(cmd.Process.Pid, handle); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	if err := os.WriteFile(goFlag, []byte("go"), 0o600); err != nil {
		t.Fatalf("write goFlag: %v", err)
	}
	if got := strings.TrimSpace(afterExec.wait(t)); got != "post "+routeExecPostArg {
		t.Fatalf("post-exec signal = %q, want post from exec'd image %q", got, routeExecPostArg)
	}
	// Let several polls pass after exec; the route must not be stopped yet.
	time.Sleep(80 * time.Millisecond)
	if _, err := os.Stat(handle); !errors.Is(err, os.ErrNotExist) {
		data, _ := os.ReadFile(handle)
		t.Fatalf("route stopped prematurely after owner exec: err=%v content=%q", err, string(data))
	}
	_ = cmd.Process.Kill()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("exec owner did not exit after kill")
	}
	content := string(routeWaitFile(t, handle, 5*time.Second))
	want := fmt.Sprintf("argv0=ccmorph\narg1=_route_stop\narg2=%s\n", handle)
	if content != want {
		t.Fatalf("route stop invocation after exec exit = %q, want %q", content, want)
	}
}

func TestRouteLifetimeOwnerBindingArgv0(t *testing.T) {
	core := routeCoreCopy(t)
	handle := filepath.Join(t.TempDir(), "stop.log")
	owner := exec.Command("/bin/sh", "-c", "exit 0")
	if err := owner.Run(); err != nil {
		t.Fatalf("run short-lived owner: %v", err)
	}
	if err := (&RouteWatcher{CorePath: core}).Retire(owner.Process.Pid, handle); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	content := string(routeWaitFile(t, handle, 5*time.Second))
	want := fmt.Sprintf("argv0=ccmorph\narg1=_route_stop\narg2=%s\n", handle)
	if content != want {
		t.Fatalf("route stop invocation = %q, want %q", content, want)
	}
}

func TestRouteLifetimeEmptyHandle(t *testing.T) {
	missingBash := filepath.Join(t.TempDir(), "missing-bash")
	watcher := &RouteWatcher{CorePath: "core", BashPath: missingBash}
	if err := watcher.Retire(1234, ""); err != nil {
		t.Fatalf("Retire with empty handle = %v, want nil no-op", err)
	}
	if err := (&RouteWatcher{CorePath: "core"}).Retire(1234, ""); err != nil {
		t.Fatalf("Retire with empty handle = %v, want nil no-op", err)
	}
	for _, pid := range []int{0, -7} {
		err := watcher.Retire(pid, "handle")
		if err == nil || !strings.Contains(err.Error(), "owner pid must be positive") {
			t.Fatalf("Retire(pid=%d) error = %v, want positive owner refusal", pid, err)
		}
	}
	if err := (&RouteWatcher{BashPath: missingBash}).Retire(1234, "handle"); err == nil || !strings.Contains(err.Error(), "empty core path") {
		t.Fatalf("Retire without core error = %v, want empty core refusal", err)
	}
	var nilWatcher *RouteWatcher
	if err := nilWatcher.Retire(1234, "handle"); err == nil || !strings.Contains(err.Error(), "nil watcher") {
		t.Fatalf("Retire on nil watcher error = %v, want nil watcher refusal", err)
	}
	if err := watcher.Retire(1234, "handle"); err == nil || !strings.Contains(err.Error(), "route watcher start") {
		t.Fatalf("Retire with missing bash error = %v, want start failure", err)
	}
}

func TestRouteLifetimePipeHygiene(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ROUTE_PIPE") != "" {
		return
	}
	owner := startRouteOwner(t)
	started, ok := agentproxy.ProcStarted(owner.cmd.Process.Pid)
	if !ok {
		t.Fatalf("ProcStarted(%d) returned !ok", owner.cmd.Process.Pid)
	}
	fx := newRouteWatchFixture(t, started)
	handle := "provider|5151|route|auth|holder"
	cmd := exec.Command(os.Args[0], "-test.run=^TestRouteLifetimePipeHygieneDriver$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_TEST_ROUTE_PIPE=1",
		"CCMORPH_TEST_ROUTE_OWNER="+strconv.Itoa(owner.cmd.Process.Pid),
		"CCMORPH_TEST_ROUTE_CORE="+fx.core,
		"CCMORPH_TEST_ROUTE_HANDLE="+handle,
		"CCMORPH_TEST_ROUTE_POLL_FILE="+fx.poll.path,
		"CCMORPH_TEST_ROUTE_STOP_FILE="+fx.stop.path,
		"CCMORPH_TEST_ROUTE_START_FILE="+fx.startFile,
	)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("route watcher kept the invoking command's output pipe open: stdout=%q stderr=%q", out.String(), errb.String())
	}
	if err != nil {
		t.Fatalf("driver failed: %v stdout=%q stderr=%q", err, out.String(), errb.String())
	}
	if got := fx.poll.wait(t); strings.TrimSpace(got) != "poll" {
		t.Fatalf("watcher poll signal after launcher exit = %q, want poll", got)
	}
	fx.stop.none(t)
	owner.killAndWait(t)
	got := fx.stop.wait(t)
	want := "_route_stop\n" + handle + "\n"
	if got != want {
		t.Fatalf("route stop invocation after owner exit = %q, want %q", got, want)
	}
}

func TestRouteLifetimePipeHygieneDriver(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ROUTE_PIPE") == "" {
		return
	}
	ownerPID, err := strconv.Atoi(os.Getenv("CCMORPH_TEST_ROUTE_OWNER"))
	if err != nil {
		t.Fatalf("owner pid: %v", err)
	}
	watcher := &RouteWatcher{
		CorePath:     os.Getenv("CCMORPH_TEST_ROUTE_CORE"),
		PollInterval: 10 * time.Millisecond,
		Env: []string{
			"PATH=" + routeWatchTestPATH,
			"ROUTE_POLL_FILE=" + os.Getenv("CCMORPH_TEST_ROUTE_POLL_FILE"),
			"ROUTE_STOP_FILE=" + os.Getenv("CCMORPH_TEST_ROUTE_STOP_FILE"),
			"ROUTE_START_FILE=" + os.Getenv("CCMORPH_TEST_ROUTE_START_FILE"),
		},
	}
	if err := watcher.Retire(ownerPID, os.Getenv("CCMORPH_TEST_ROUTE_HANDLE")); err != nil {
		t.Fatalf("Retire: %v", err)
	}
}
