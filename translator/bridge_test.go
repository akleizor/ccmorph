package translator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/shim"
)

func TestBridgeNativeEndpoints(t *testing.T) {
	const listing = `{"data":[{"id":"code","owned_by":"openai","context_length":9007199254740993,"max_completion_tokens":100},{"id":"gemini-pro","owned_by":"antigravity"},{"id":"claude-test","owned_by":"antigravity"},{"id":"grok-model","owned_by":"xai"},{"id":"other","type":"kimi-ai"}]}`
	for _, tc := range []struct{ model, path, field, answer string }{
		{"code", "/v1/responses", "input", `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`},
		{"gemini-pro", "/v1beta/models/gemini-pro:streamGenerateContent?alt=sse", "contents", `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`},
		{"claude-test", "/v1/messages", "messages", `{"content":[{"type":"text","text":"ok"}]}`},
		{"grok-model", "/v1/responses", "input", `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`},
		{"other", "/v1/chat/completions", "messages", `{"choices":[{"message":{"content":"ok"}}]}`},
		{"unlisted", "/v1/responses", "input", `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`},
	} {
		t.Run(tc.model, func(t *testing.T) {
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/v1/models" {
					if r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("Anthropic-Version") != "" {
						t.Errorf("unexpected listing headers %v", r.Header)
					}
					io.WriteString(w, listing)
					return
				}
				body, err := decode(r.Body)
				if r.Method != "POST" || r.URL.RequestURI() != tc.path || err != nil || len(array(body[tc.field])) != 1 {
					t.Errorf("unexpected provider request: %s %s %v %v", r.Method, r.URL, body, err)
				}
				if tc.field == "contents" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", tc.answer)
					return
				}
				io.WriteString(w, tc.answer)
			}))
			defer gw.Close()
			s := newBridge(gw.URL, "test-key", "codex")
			r := httptest.NewRequest("GET", "/v1/models", nil)
			r.Header.Set("X-Api-Key", "test-key")
			r.Header.Set("Anthropic-Version", "2023-06-01")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != listing {
				t.Fatalf("listing changed: %s", w.Body)
			}
			r = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, tc.model, tc.field == "contents")))
			r.Header.Set("X-Api-Key", "test-key")
			w = httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok"`) || w.Header().Get(shim.PreserveToolIDsHeader) != "true" {
				t.Fatalf("response %d %v %s", w.Code, w.Header(), w.Body)
			}
		})
	}
}

func TestBridgeRefreshOnMiss(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"alias","type":"gemini"}]}`)
		case "/v1beta/models/alias:generateContent":
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"fresh"}]}}]}`)
		default:
			t.Errorf("wrong route: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer gw.Close()
	if got := send(t, newBridge(gw.URL, "test-key", "codex"), `{"model":"alias"}`); !strings.Contains(got, "fresh") {
		t.Fatal(got)
	}
}

func TestBridgeThrottlesUnlistedModelRefresh(t *testing.T) {
	var listCalls atomic.Int32
	var listAlias atomic.Bool
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			listCalls.Add(1)
			if listAlias.Load() {
				io.WriteString(w, `{"data":[{"id":"unlisted","type":"gemini"}]}`)
			} else {
				io.WriteString(w, `{"data":[{"id":"known","owned_by":"openai"}]}`)
			}
		case "/v1/responses":
			io.WriteString(w, `{"output":[{"type":"message","content":[{"type":"output_text","text":"fallback"}]}]}`)
		case "/v1beta/models/unlisted:generateContent":
			io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"discovered"}]}}]}`)
		default:
			t.Errorf("unexpected path: %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer gw.Close()

	now := time.Unix(1_700_000_000, 0)
	s := newBridge(gw.URL, "test-key", "codex")
	s.bridge.now = func() time.Time { return now }

	// First request triggers one listing refresh, then falls back to provider dialect.
	if got := send(t, s, `{"model":"unlisted"}`); !strings.Contains(got, "fallback") {
		t.Fatalf("first unlisted: %s", got)
	}
	// Repeat requests within TTL must not re-fetch /v1/models.
	now = now.Add(bridgeMissRefreshTTL - time.Second)
	if got := send(t, s, `{"model":"unlisted"}`); !strings.Contains(got, "fallback") {
		t.Fatalf("second unlisted: %s", got)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("GET /v1/models called %d times within TTL, want 1", got)
	}

	// Once TTL elapses, a miss refreshes the catalog and picks up a newly listed model.
	listAlias.Store(true)
	now = now.Add(2 * time.Second)
	if got := send(t, s, `{"model":"unlisted"}`); !strings.Contains(got, "discovered") {
		t.Fatalf("post-TTL unlisted: %s", got)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("GET /v1/models called %d times after TTL, want 2", got)
	}
}

// Liveness is held through an inherited pipe fd instead of kill(pid, 0): a
// killed descendant turns into a zombie that still answers signal 0 on Linux
// until init reaps it, but a zombie has already released its file
// descriptors, so EOF on the read end proves the whole group is gone without
// the test having to reap reparented processes it must not own.
func TestStopBridgeProcessStopsProcessGroup(t *testing.T) {
	// Each script raises its defenses and spawns its descendant, then writes
	// 'r' to fd 3; stopping before that handshake races the exec and would
	// pass without any descendant ever existing.
	for _, tc := range []struct{ name, script string }{
		{"child and grandchild exit on group TERM", `sleep 30 & printf r >&3; wait`},
		{"child ignores TERM, group is killed", `trap "" TERM; sleep 30 & printf r >&3; wait`},
		{"grandchild ignores TERM after child exits", `sh -c 'trap "" TERM; printf r >&3; sleep 30' & wait`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			cmd := exec.Command("/bin/sh", "-c", tc.script)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.ExtraFiles = []*os.File{w} // fd 3, held by the child and every descendant
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			t.Cleanup(func() { // no descendant outlives the test on any failure path
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			})
			ready := make(chan error, 1)
			go func() {
				buf := make([]byte, 1)
				n, err := r.Read(buf)
				if err == nil && (n != 1 || buf[0] != 'r') {
					err = fmt.Errorf("liveness pipe read %d bytes %q", n, buf)
				}
				ready <- err
			}()
			select {
			case err := <-ready:
				if err != nil {
					t.Fatalf("group never reported ready: %v", err)
				}
			case <-time.After(BridgeStopGrace):
				t.Fatal("group never reported ready")
			}
			died := make(chan struct{})
			go func() { _ = cmd.Wait(); close(died) }()

			stopBridgeProcess(cmd, died)

			// The direct child must be reaped through died, never left a
			// zombie, and stopBridgeProcess must have returned by now.
			select {
			case <-died:
			default:
				t.Fatal("direct child not reaped when stopBridgeProcess returned")
			}
			released := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, r)
				released <- err
			}()
			select {
			case err := <-released:
				if err != nil {
					t.Fatalf("read group liveness pipe: %v", err)
				}
			case <-time.After(2 * BridgeStopGrace):
				t.Fatal("a process in the bridge group outlived stopBridgeProcess")
			}
		})
	}
}

func TestBridgeShutdownWithActiveStream(t *testing.T) {
	const shutdownLimit = 3 * time.Second
	const event = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	ready := filepath.Join(t.TempDir(), "provider-ready")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			// Don't publish the bridge until the child has installed SIGTERM ignore.
			if _, err := os.Stat(ready); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"data":[{"id":"claude-test"}]}`)
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, event)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan int, 1)
	done := make(chan struct{})
	var bridgeErr error
	go func() {
		defer close(done)
		args := []string{"/bin/sh", "-c", `trap '' TERM; : > "$1"; exec sleep 30`, "provider", ready}
		bridgeErr = runBridge(ctx, addr.Port, upstream.Listener.Addr().(*net.TCPAddr).Port, "anthropic", "test-key", args, func(pid int) error {
			started <- pid
			return nil
		})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(shutdownLimit):
			select {
			case pid := <-started:
				_ = syscall.Kill(pid, syscall.SIGKILL)
			default:
			}
			t.Error("bridge did not stop during test cleanup")
		}
	}()

	// Bound startup and the stream read independently of the shutdown assertion.
	startCtx, cancelStart := context.WithTimeout(t.Context(), 2*shutdownLimit)
	defer cancelStart()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var dialer net.Dialer
	for {
		conn, err := dialer.DialContext(startCtx, "tcp4", addr.String())
		if err == nil {
			conn.Close()
			break
		}
		select {
		case <-done:
			t.Fatalf("bridge exited before listening: %v", bridgeErr)
		case <-startCtx.Done():
			t.Fatalf("bridge did not start listening: %v", err)
		case <-ticker.C:
		}
	}
	requestCtx, cancelRequest := context.WithTimeout(t.Context(), 2*shutdownLimit)
	defer cancelRequest()
	url := "http://" + addr.String() + "/v1/messages"
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, url, strings.NewReader(`{"model":"claude-test","messages":[{"role":"user","content":"hi"}],"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", "test-key")
	resp, err := upstream.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, len(event))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || resp.StatusCode != http.StatusOK || string(buf) != event {
		t.Fatalf("expected active SSE stream, got HTTP %d, %q, %v", resp.StatusCode, buf, err)
	}

	// Sequential waits would take at least 3.5s even with the reduced budgets.
	deadline := time.NewTimer(shutdownLimit)
	defer deadline.Stop()
	cancel()
	select {
	case <-done:
		if !errors.Is(bridgeErr, context.DeadlineExceeded) {
			t.Errorf("expected shutdown to time out on the active stream, got %v", bridgeErr)
		}
		if err := syscall.Kill(<-started, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("TERM-ignoring provider was not reaped: signal 0 returned %v", err)
		}
	case <-deadline.C:
		t.Fatalf("bridge did not stop within %v of cancellation", shutdownLimit)
	}
}
