package acpbridge

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestMain(m *testing.M) {
	if gorace := os.Getenv("GORACE"); !strings.Contains(gorace, "atexit_sleep_ms") {
		if gorace != "" {
			gorace += " "
		}
		os.Setenv("GORACE", gorace+"atexit_sleep_ms=0")
	}
	os.Exit(m.Run())
}

func TestServeHelperProcess(t *testing.T) {
	if os.Getenv("ACP_SERVE_HELPER") != "1" {
		return
	}
	args := strings.Split(os.Getenv("ACP_SERVE_ARGS"), "\n")
	os.Exit((&Server{Backend: testBackend()}).Serve(args))
}

func TestServeShutdownKillsTermIgnoringTurnGroup(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			tmp := filepath.Join(t.TempDir(), "ccmorph-bridge-test")
			pgidFile := filepath.Join(t.TempDir(), "child.pgid")
			cli := fakeCLI(t, `trap '' TERM
printf '%d\n' "$$" > '`+pgidFile+`'
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sleep 60 &
      wait
      ;;
  esac
done`)

			cmd := exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$")
			cmd.Env = append(os.Environ(),
				"HOME="+home,
				"ACP_SERVE_HELPER=1",
				"CCMORPH_BRIDGE_KEY=test-key",
				"ACP_SERVE_ARGS="+strings.Join([]string{"--port", "0", "--tmp", tmp, "--bin", cli}, "\n"),
			)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}

			sc := bufio.NewScanner(stdout)
			if !sc.Scan() || !strings.HasPrefix(sc.Text(), "PORT=") {
				_ = cmd.Process.Kill()
				t.Fatalf("expected PORT=<n>, got %q", sc.Text())
			}
			port := strings.TrimPrefix(sc.Text(), "PORT=")

			// Start an in-flight turn in the background.
			go func() {
				req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+port+"/v1/messages",
					strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hang"}]}`))
				req.Header.Set("x-api-key", "test-key")
				_, _ = http.DefaultClient.Do(req)
			}()

			// Wait for fake CLI to record its PGID.
			var childPGID int
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if raw, err := os.ReadFile(pgidFile); err == nil {
					if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &childPGID); err == nil && childPGID > 0 {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
			}
			if childPGID <= 0 {
				_ = cmd.Process.Kill()
				t.Fatal("fake CLI did not start")
			}

			_ = cmd.Process.Signal(sig)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("Serve exited non-zero on %v: %v", sig, err)
			}
			if proc.ProbeGroup(childPGID) != proc.Gone {
				_ = syscall.Kill(-childPGID, syscall.SIGKILL)
				t.Fatalf("child pgid %d survived Serve %v shutdown", childPGID, sig)
			}
		})
	}
}

func TestACPShutdownBoundsHungHandler(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer ts.Close()
	defer close(release)
	client := ts.Client()
	client.Timeout = 2 * time.Second
	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s := &Server{}
	shutdown := make(chan error, 1)
	go func() { shutdown <- s.shutdownHTTP(ts.Config, 50*time.Millisecond) }()
	deadline := time.NewTimer(250 * time.Millisecond)
	defer deadline.Stop()
	select {
	case err := <-shutdown:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown error = %v, want deadline exceeded", err)
		}
	case <-deadline.C:
		t.Fatal("shutdown blocked on the hung handler")
	}
	read := make(chan error, 1)
	go func() { _, err := io.ReadAll(resp.Body); read <- err }()
	select {
	case err := <-read:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("active connection read error = %v, want unexpected EOF", err)
		}
	case <-deadline.C:
		t.Fatal("shutdown returned without force-closing the active connection")
	}
}
