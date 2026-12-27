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
	"testing"
	"time"
)

// TestMain lets a copied test binary act as the fake core for the detached
// route watcher's `exec -a ccmorph <core> _route_stop <handle>` call. The
// handle is the stop log path; ordinary test runs never have this argv shape.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "_route_stop" {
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
	os.Exit(m.Run())
}

func routeCoreCopy(t *testing.T) string {
	t.Helper()
	core := filepath.Join(t.TempDir(), "ccmorph-core")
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

type routeWatchFixture struct {
	binDir   string
	core     string
	poll     *testFIFOSignal
	stop     *testFIFOSignal
	pollFlag string
}

func newRouteWatchFixture(t *testing.T) *routeWatchFixture {
	t.Helper()
	poll := newTestFIFOSignal(t)
	stop := newTestFIFOSignal(t)
	binDir := t.TempDir()
	pollFlag := filepath.Join(t.TempDir(), "polled")
	sleepScript := "#!/bin/sh\n" +
		"if [ ! -e \"$ROUTE_POLL_FLAG\" ]; then\n" +
		"  : > \"$ROUTE_POLL_FLAG\"\n" +
		"  printf 'poll\\n' > \"$ROUTE_POLL_FIFO\"\n" +
		"fi\n" +
		"exec /bin/sleep \"$@\"\n"
	writeTestFile(t, filepath.Join(binDir, "sleep"), sleepScript)
	core := writeAdapterTestCore(t, "printf '%s\\n' \"$1\" \"$2\" > \"$ROUTE_STOP_FIFO\"")
	return &routeWatchFixture{
		binDir:   binDir,
		core:     core,
		poll:     poll,
		stop:     stop,
		pollFlag: pollFlag,
	}
}

func (f *routeWatchFixture) env() []string {
	return []string{
		"PATH=" + f.binDir + ":/usr/bin:/bin",
		"ROUTE_POLL_FLAG=" + f.pollFlag,
		"ROUTE_POLL_FIFO=" + f.poll.path,
		"ROUTE_STOP_FIFO=" + f.stop.path,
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
	fx := newRouteWatchFixture(t)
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

func TestRouteLifetimeOwnerBindingArgv0(t *testing.T) {
	core := routeCoreCopy(t)
	handle := filepath.Join(t.TempDir(), "stop.log")
	owner := exec.Command("/bin/sh", "-c", "exit 0")
	if err := owner.Run(); err != nil {
		t.Fatalf("run short-lived owner: %v", err)
	}
	if err := RetireRouteWith(core, owner.Process.Pid, handle); err != nil {
		t.Fatalf("RetireRouteWith: %v", err)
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
	if err := RetireRouteWith("core", 1234, ""); err != nil {
		t.Fatalf("RetireRouteWith with empty handle = %v, want nil no-op", err)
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
	fx := newRouteWatchFixture(t)
	handle := "provider|5151|route|auth|holder"
	cmd := exec.Command(os.Args[0], "-test.run=^TestRouteLifetimePipeHygieneDriver$")
	cmd.Env = append(os.Environ(),
		"CCMORPH_TEST_ROUTE_PIPE=1",
		"CCMORPH_TEST_ROUTE_OWNER="+strconv.Itoa(owner.cmd.Process.Pid),
		"CCMORPH_TEST_ROUTE_CORE="+fx.core,
		"CCMORPH_TEST_ROUTE_HANDLE="+handle,
		"CCMORPH_TEST_ROUTE_PATH="+fx.binDir+":/usr/bin:/bin",
		"ROUTE_POLL_FLAG="+fx.pollFlag,
		"ROUTE_POLL_FIFO="+fx.poll.path,
		"ROUTE_STOP_FIFO="+fx.stop.path,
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
			"PATH=" + os.Getenv("CCMORPH_TEST_ROUTE_PATH"),
			"ROUTE_POLL_FLAG=" + os.Getenv("ROUTE_POLL_FLAG"),
			"ROUTE_POLL_FIFO=" + os.Getenv("ROUTE_POLL_FIFO"),
			"ROUTE_STOP_FIFO=" + os.Getenv("ROUTE_STOP_FIFO"),
		},
	}
	if err := watcher.Retire(ownerPID, os.Getenv("CCMORPH_TEST_ROUTE_HANDLE")); err != nil {
		t.Fatalf("Retire: %v", err)
	}
}
