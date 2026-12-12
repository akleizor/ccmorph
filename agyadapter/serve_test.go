package agyadapter

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestServeHelperProcess re-execs Serve inside a child process for
// TestServeShutdownKillsTermIgnoringTurnGroup; normal test runs return at once.
func TestServeHelperProcess(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_AGY_SERVE") != "1" {
		return
	}
	os.Exit(Serve([]string{
		"--port", "0",
		"--tmp", os.Getenv("CCMORPH_TEST_AGY_TMP"),
		"--agy", os.Getenv("CCMORPH_TEST_AGY_BIN"),
	}))
}

// TestServeShutdownKillsTermIgnoringTurnGroup pins #1242 and #1327: retiring an
// agy bridge with SIGTERM while a turn (or background prewarm) is in flight
// must join the unwinding net/http conn goroutines (no -race exit 66) and must
// not exit before the child process group (including a TERM-ignoring agy and
// its tool child) is confirmed gone via SIGTERM→SIGKILL escalation.
func TestServeShutdownKillsTermIgnoringTurnGroup(t *testing.T) {
	cases := []struct {
		name       string
		warmupTurn bool
		script     string
	}{
		{
			name: "prewarm-in-flight",
			script: `trap '' TERM
printf '%s' "$$" > "$AGY_STUB_DIR/pgid"
sh -c 'trap "" TERM; printf ready > "$AGY_STUB_DIR/ready"; exec sleep 60' &
sleep 60`,
		},
		{
			name:       "turn-after-prewarm-issue-1327",
			warmupTurn: true,
			script: `trap '' TERM
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      if [ ! -f "$AGY_STUB_DIR/warmed" ]; then
        printf 1 > "$AGY_STUB_DIR/warmed"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}\n'
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1}}}\n' "$id"
      else
        printf '%s' "$$" > "$AGY_STUB_DIR/pgid"
        sh -c 'trap "" TERM; printf ready > "$AGY_STUB_DIR/ready"; exec sleep 60' &
        sleep 60
      fi
      ;;
  esac
done`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub, dir := stubAgy(t, tc.script)
			t.Cleanup(func() { killStubGroup(dir) })

			serveCmd := exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$")
			serveCmd.Env = append(os.Environ(),
				"CCMORPH_TEST_AGY_SERVE=1",
				"CCMORPH_TEST_AGY_TMP="+dir,
				"CCMORPH_TEST_AGY_BIN="+stub,
				"CCMORPH_STATE_DIR="+dir,
				"CCMORPH_AGY_KEY=shutdown-test-key",
				"AGY_STUB_DIR="+dir,
			)
			stdout, err := serveCmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := serveCmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = serveCmd.Process.Kill() })

			portLine := make(chan string, 1)
			go func() {
				sc := bufio.NewScanner(stdout)
				if sc.Scan() {
					portLine <- sc.Text()
					return
				}
				portLine <- ""
			}()
			var port string
			select {
			case line := <-portLine:
				var ok bool
				port, ok = strings.CutPrefix(line, "PORT=")
				if !ok || port == "" {
					t.Fatalf("Serve banner = %q, want PORT=<n>", line)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Serve never printed PORT=<n>")
			}

			postTurn := func(disableKeepAlives bool) (*http.Response, error) {
				req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+port+"/v1/messages",
					strings.NewReader(`{"model":"gemini-4-carbon-low","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
				if err != nil {
					return nil, err
				}
				req.Header.Set("x-api-key", "shutdown-test-key")
				req.Header.Set("content-type", "application/json")
				return (&http.Client{Transport: &http.Transport{
					Proxy:             nil,
					DisableKeepAlives: disableKeepAlives,
				}}).Do(req)
			}

			if tc.warmupTurn {
				resp, err := postTurn(true)
				if err != nil {
					t.Fatalf("warmup turn failed: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("warmup turn status = %d, want 200", resp.StatusCode)
				}
			}

			// Put one turn in flight against the running bridge.
			reqDone := make(chan struct{})
			go func() {
				defer close(reqDone)
				resp, err := postTurn(false)
				if err == nil {
					resp.Body.Close()
				}
			}()

			waitForFile(t, filepath.Join(dir, "ready"))
			pgid, err := strconv.Atoi(strings.TrimSpace(readStubFile(t, dir, "pgid")))
			if err != nil || pgid <= 0 {
				t.Fatalf("bad stub pgid: %v", err)
			}

			// Signal Serve with SIGTERM, exactly as util.bridgeStop does.
			if err := serveCmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("signal Serve: %v", err)
			}
			exited := make(chan error, 1)
			go func() { exited <- serveCmd.Wait() }()
			select {
			case err := <-exited:
				if err != nil {
					t.Fatalf("Serve exited with error after SIGTERM: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Serve did not exit after SIGTERM within 10s")
			}

			// The moment Serve exits, the entire turn process group must already be gone:
			// an exit before TERM→KILL completes orphans the agy turn (#1242).
			if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("agy turn process group %d is still alive when Serve exited (kill -pgid 0 = %v): "+
					"Serve exited before the handler's TERM→KILL escalation confirmed the group gone", pgid, err)
			}
			<-reqDone
		})
	}
}
