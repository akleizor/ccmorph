package shim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestDefaultStallAndConnectTimeout(t *testing.T) {
	s := NewServer("http://127.0.0.1:1")
	if s.transport.Stall != 0 {
		t.Fatalf("NewServer default Stall = %v, want 0 (unbounded)", s.transport.Stall)
	}
	srv, ln, err := Listen(Hooks{}, Options{Port: 0, Target: "http://127.0.0.1:1"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("Listen default: %v", err)
	}
	defer ln.Close()
	if got := srv.Handler.(*Server).transport.Stall; got != 0 {
		t.Fatalf("Listen default Stall = %v, want 0 (unbounded)", got)
	}
	if got := ConnectTimeout(s.transport.Stall); got != maxConnectTimeout {
		t.Fatalf("ConnectTimeout(0) = %v, want %v", got, maxConnectTimeout)
	}
	if got := ConnectTimeout(5 * time.Second); got != 5*time.Second {
		t.Fatalf("ConnectTimeout(5s) = %v, want 5s", got)
	}
}

func TestClientCancelAbortsUpstreamWithoutStallTimeout(t *testing.T) {
	started := make(chan struct{}, breakerFailures)
	aborted := make(chan struct{}, breakerFailures)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
		aborted <- struct{}{}
	}))
	defer upstream.Close()

	s := NewServer(upstream.URL)
	s.policy.RetryTransport = true
	s.policy.Breaker = NewBreaker()
	s.transport.Sleep = func(time.Duration) {}
	front := httptest.NewServer(s)
	defer front.Close()

	for range breakerFailures {
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, "POST", front.URL+"/v1/messages", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			done <- err
		}()
		<-started
		cancel()
		select {
		case <-aborted:
		case <-time.After(3 * time.Second):
			t.Fatal("cancelling client request did not abort upstream")
		}
		<-done
	}
	if s.policy.Breaker.wait() != nil {
		t.Fatal("client cancels must not open the provider breaker")
	}
}

// TestListenRefusesUnusableTimeouts pins #770's intentional change: both
// seconds knobs share util.EnvSeconds, so a zero stall (which used to end
// every request at once with "gateway sent nothing for 0s") and an
// out-of-range one (which wraps or saturates depending on the architecture)
// stop the shim at start-up with an error naming the knob; a sub-nanosecond
// stall truncates to that same zero and is refused with them.
func TestListenRefusesUnusableTimeouts(t *testing.T) {
	for _, tc := range []struct{ knob, raw string }{
		{"CCMORPH_STALL_TIMEOUT", "0"},
		{"CCMORPH_STALL_TIMEOUT", "1e300"},
		{"CCMORPH_STALL_TIMEOUT", "1e-10"},
		{"CCMORPH_STALL_TIMEOUT", "9223372036.0000001"},
		{"CCMORPH_RETRY_BASE", "0"},
		{"CCMORPH_RETRY_BASE", "9223372037"},
	} {
		getenv := func(k string) string {
			if k == tc.knob {
				return tc.raw
			}
			return ""
		}
		_, _, err := Listen(Hooks{}, Options{Target: "http://x"}, getenv)
		if err == nil {
			t.Errorf("%s=%q: Listen accepted it", tc.knob, tc.raw)
			continue
		}
		if !strings.Contains(err.Error(), tc.knob) {
			t.Errorf("%s=%q: error %q does not name the knob", tc.knob, tc.raw, err)
		}
	}
}

func TestOrphanedShimStopsEvenWithActiveRequest(t *testing.T) {
	// A PID of zero can never name a launcher. Advance the poll timer without sleeping.
	synctest.Test(t, func(t *testing.T) {
		<-watchShimParent(t.Context(), []string{"0"})
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	started, stopped := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	})}
	defer srv.Close()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	request := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		request <- err
	}()
	select {
	case <-started:
	case err := <-request:
		t.Fatalf("request did not reach handler: %v", err)
	}
	if err := Shutdown(srv, ln, shimShutdownTimeout); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected stalled request to force close, got %v", err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("forced close did not cancel the request")
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Serve returned %v", err)
	}
}

const shimTestSignalWait = 5 * time.Second

func TestShimSIGTERMReapsAdapterHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_SHIM_SIGTERM") != "1" {
		return
	}
	os.Exit(runShim(Hooks{}, []string{"shim", "0", os.Getenv("CCMORPH_TEST_UPSTREAM")}))
}

func waitForPIDPair(t *testing.T, path string) (int, int) {
	t.Helper()
	deadline := time.Now().Add(shimTestSignalWait)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) == 2 {
				p1, e1 := strconv.Atoi(fields[0])
				p2, e2 := strconv.Atoi(fields[1])
				if e1 == nil && e2 == nil && p1 > 0 && p2 > 0 {
					return p1, p2
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID pair in %s", path)
	return 0, 0
}

func writeSlowRollbackAdapter(t *testing.T, dir, trapDelay string) (string, string, string) {
	t.Helper()
	adapter, pids, route := filepath.Join(dir, "ccmorph-core"), filepath.Join(dir, "pids"), filepath.Join(dir, "route")
	writeExecutableAdapter(t, adapter, "#!/bin/sh\ncd -- \"${0%/*}\" || exit 1\n"+
		"trap 'sleep "+trapDelay+"; printf previous > route; kill \"$child\" 2>/dev/null; wait \"$child\" 2>/dev/null; exit 0' TERM\n"+
		"printf replacement > route\n/bin/sleep 60 &\nchild=$!\n"+
		"printf '%s %s\\n' \"$$\" \"$child\" > pids.tmp && mv pids.tmp pids\nwait \"$child\"\n")
	return adapter, pids, route
}

func assertReapedAndRolledBack(t *testing.T, adapterPID, childPID int, routePath string) {
	t.Helper()
	if err := syscall.Kill(adapterPID, 0); err != syscall.ESRCH {
		t.Errorf("adapter %d still alive at exit: %v", adapterPID, err)
	}
	if err := syscall.Kill(childPID, 0); err != syscall.ESRCH {
		t.Errorf("child %d still alive at exit: %v", childPID, err)
	}
	if raw, err := os.ReadFile(routePath); err != nil || string(raw) != "previous" {
		t.Errorf("route at exit = %q, %v; want previous", raw, err)
	}
}

func TestShimSIGTERMReapsEnsureAdapterBeforeExit(t *testing.T) {
	dir := t.TempDir()
	// Outlast shimShutdownTimeout (500ms) so exit proves the shim joined preparation cleanup.
	adapter, pidsPath, routePath := writeSlowRollbackAdapter(t, dir, "0.7")
	spec, err := json.Marshal(map[string]any{
		"adapter": adapter, "profile": "p", "config": "/c", "port": 1,
		"identity": "i", "key_sha256": sha256Hex("test-key"), "timeout": 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestShimSIGTERMReapsAdapterHelper$")
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_STATE_HOME="+filepath.Join(dir, "state"),
		"XDG_CONFIG_HOME="+filepath.Join(dir, "config"), "CCMORPH_STATE_DIR="+filepath.Join(dir, "profiles"),
		"CCMORPH_TEST_SHIM_SIGTERM=1", "CCMORPH_TEST_UPSTREAM=http://127.0.0.1:1", "CCMORPH_MODEL_ROUTE="+string(spec))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()
	var adapterPID, childPID int
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		if adapterPID > 0 {
			_ = syscall.Kill(-adapterPID, syscall.SIGKILL)
		}
		if childPID > 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read shim banner: %v (stderr: %s)", err, stderr.String())
	}
	go io.Copy(io.Discard, stdout)
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+strings.TrimPrefix(strings.Fields(line)[1], ":")+"/v1/messages", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("x-api-key", "test-key")
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	adapterPID, childPID = waitForPIDPair(t, pidsPath)
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waitErr:
		if err != nil {
			t.Fatalf("shim exited with %v (stderr: %s)", err, stderr.String())
		}
	case <-time.After(shimTestSignalWait):
		t.Fatalf("shim did not exit after SIGTERM (stderr: %s)", stderr.String())
	}
	assertReapedAndRolledBack(t, adapterPID, childPID, routePath)
}

func TestParentWatchRejectsReusedPID(t *testing.T) {
	pid := os.Getpid()
	start, ok := proc.StartToken(pid)
	if !ok || start == "" {
		t.Fatal("own PID has no start token")
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gone := watchShimParentWithStart(ctx, []string{strconv.Itoa(pid)}, func(readPID int) (string, bool) {
			if readPID != pid {
				t.Errorf("read start token for %d, want %d", readPID, pid)
			}
			// No watcher goroutine exists until the capture returns. Simulate the
			// PID being reused before its first liveness check.
			captured := start
			start += "-replacement"
			return captured, true
		})
		synctest.Wait()
		select {
		case <-gone:
		default:
			t.Fatal("shim did not stop after the parent start token changed")
		}
	})
}
