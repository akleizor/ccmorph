package shim

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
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
// seconds knobs share wire.EnvSeconds, so a zero stall (which used to end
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

func TestShimShutdownJoinsPreparation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		rolledBack := false
		srv, ln, err := Listen(Hooks{}, Options{Target: "http://127.0.0.1:1", EnsureModel: func(ctx context.Context, _ string) error {
			close(started)
			<-ctx.Done()
			time.Sleep(2 * shimShutdownTimeout)
			rolledBack = true
			return ctx.Err()
		}}, func(key string) string {
			if key == "CCMORPH_MODEL_ROUTE" {
				return `{"key_sha256":"k","timeout":30}`
			}
			return ""
		})
		if err != nil {
			t.Fatal(err)
		}
		routes := srv.Handler.(*Server).Routes
		done := make(chan string, 1)
		go func() { done <- routes.ensure(parseDoc([]byte(`{"model":"m"}`)), "k", nil, pathMessages) }()
		<-started
		if err := Shutdown(srv, ln, shimShutdownTimeout); err != nil {
			t.Fatal(err)
		}
		if !rolledBack {
			t.Fatal("shutdown returned before preparation rolled back")
		}
		if got := <-done; got != deadlineRefusal("m") {
			t.Fatalf("refusal %q", got)
		}
	})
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
