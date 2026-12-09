package agyadapter

import (
	"bufio"
	"errors"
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

// TestServeShutdownKillsTermIgnoringTurnGroup pins #1242: retiring an agy
// bridge with SIGTERM while a turn is in flight must not exit before the turn's
// process group (including a TERM-ignoring agy and its tool child) is confirmed
// gone via SIGTERM→SIGKILL escalation.
func TestServeShutdownKillsTermIgnoringTurnGroup(t *testing.T) {
	stub, dir := stubAgy(t, `trap '' TERM
printf '%s' "$$" > "$AGY_STUB_DIR/pgid"
sh -c 'trap "" TERM; printf ready > "$AGY_STUB_DIR/ready"; exec sleep 60' &
sleep 60`)
	t.Cleanup(func() { killStubGroup(dir) })

	serveCmd := exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$")
	serveCmd.Env = append(os.Environ(),
		"CCMORPH_TEST_AGY_SERVE=1",
		"CCMORPH_TEST_AGY_TMP="+dir,
		"CCMORPH_TEST_AGY_BIN="+stub,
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

	// Put one turn in flight against the running bridge.
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+port+"/v1/messages",
			strings.NewReader(`{"model":"gemini-4-carbon-low","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			return
		}
		req.Header.Set("x-api-key", "shutdown-test-key")
		req.Header.Set("content-type", "application/json")
		resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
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
}
