package main

import (
	"bufio"
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func fakeAgy(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunVersionAndBadUsage(t *testing.T) {
	t.Parallel()

	for _, arg := range []string{"version", "--version"} {
		var out, errBuf bytes.Buffer
		if rc := run([]string{arg}, &out, &errBuf); rc != 0 {
			t.Errorf("run(%q) = %d, want 0 (stderr=%q)", arg, rc, errBuf.String())
		}
		if got := strings.TrimSpace(out.String()); got != version {
			t.Errorf("run(%q) stdout = %q, want %q", arg, got, version)
		}
	}

	for _, args := range [][]string{nil, {"unknown"}, {"--help"}} {
		var out, errBuf bytes.Buffer
		if rc := run(args, &out, &errBuf); rc != 2 {
			t.Errorf("run(%v) = %d, want 2", args, rc)
		}
		if !strings.Contains(errBuf.String(), "usage: ccmorph-driver-agy") {
			t.Errorf("run(%v) stderr = %q, want usage message", args, errBuf.String())
		}
	}
}

func TestRunVerifyLogin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	okBin := fakeAgy(t, `printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n'`)
	emptyBin := fakeAgy(t, `printf 'loading...\n'`)
	failBin := fakeAgy(t, `exit 1`)

	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"valid catalogue", []string{"verify-login", "--agy", okBin}, 0},
		{"empty catalogue", []string{"verify-login", "--agy", emptyBin}, 1},
		{"cli failure", []string{"verify-login", "--agy", failBin}, 1},
		{"bad flag", []string{"verify-login", "--no-such-flag"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if rc := run(tc.args, &out, &errBuf); rc != tc.want {
				t.Errorf("run(%v) = %d, want %d (stderr=%q)", tc.args, rc, tc.want, errBuf.String())
			}
		})
	}
}

func TestRunServe(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CCMORPH_BRIDGE_KEY", "driver-test-key")
	t.Setenv("CCMORPH_AGY_KEY", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")

	t.Run("bad flag returns 2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if rc := run([]string{"serve", "--no-such-flag"}, &out, &errBuf); rc != 2 {
			t.Fatalf("run(serve --no-such-flag) = %d, want 2", rc)
		}
	})

	t.Run("serves health and shuts down on SIGTERM", func(t *testing.T) {
		bin := fakeAgy(t, `if [ "$1" = "models" ]; then
  printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n'
  exit 0
fi
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
  esac
done`)

		origStdout := os.Stdout
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stdout = w

		exitCh := make(chan int, 1)
		tmp := t.TempDir()
		go func() {
			var errBuf bytes.Buffer
			exitCh <- run([]string{"serve", "--port", "0", "--tmp", tmp, "--agy", bin}, w, &errBuf)
		}()

		portCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			sc := bufio.NewScanner(r)
			if sc.Scan() {
				portCh <- sc.Text()
				return
			}
			if err := sc.Err(); err != nil {
				errCh <- err
				return
			}
			errCh <- errors.New("closed before PORT=")
		}()

		var port string
		select {
		case line := <-portCh:
			os.Stdout = origStdout
			_ = w.Close()
			_ = r.Close()
			var ok bool
			port, ok = strings.CutPrefix(line, "PORT=")
			if !ok || port == "" {
				t.Fatalf("expected PORT=<n>, got %q", line)
			}
		case err := <-errCh:
			os.Stdout = origStdout
			_ = w.Close()
			_ = r.Close()
			t.Fatalf("read PORT: %v", err)
		case rc := <-exitCh:
			os.Stdout = origStdout
			_ = w.Close()
			_ = r.Close()
			t.Fatalf("serve exited early: %d", rc)
		case <-time.After(10 * time.Second):
			os.Stdout = origStdout
			_ = w.Close()
			_ = r.Close()
			t.Fatal("timed out waiting for PORT=")
		}

		client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 5 * time.Second}
		resp, err := client.Get("http://127.0.0.1:" + port + "/health")
		if err != nil {
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
			<-exitCh
			t.Fatalf("GET /health: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("/health = %d, want 200", resp.StatusCode)
		}

		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		select {
		case rc := <-exitCh:
			if rc != 0 {
				t.Fatalf("serve exit code = %d, want 0", rc)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for serve shutdown")
		}
	})
}
