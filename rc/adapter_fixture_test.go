package rc

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestAdapterFixtureAvoidsFIFO guards the macOS-stable adapter fixture: the
// fake adapter child must publish readiness and termination through atomic
// regular-file signals rather than named FIFOs.
func TestAdapterFixtureAvoidsFIFO(t *testing.T) {
	src, err := os.ReadFile("adapter_test.go")
	if err != nil {
		t.Fatalf("read adapter_test.go: %v", err)
	}
	for _, banned := range []string{
		"testFIFOSignal",
		"newTestFIFOSignal",
		"writeFIFOLine",
		"syscall.Mkfifo",
		"signal.fifo",
		"TEST_SIGNAL_FIFO",
		"TEST_TERM_FIFO",
	} {
		if bytes.Contains(src, []byte(banned)) {
			t.Fatalf("adapter_test.go still references %s; use regular-file signals", banned)
		}
	}
	for _, want := range []string{
		"routeWriteSignal",
		`newRouteSignal(t, "ready.signal")`,
		`newRouteSignal(t, "term.signal")`,
		"TEST_SIGNAL_FILE",
		"TEST_TERM_FILE",
	} {
		if !bytes.Contains(src, []byte(want)) {
			t.Errorf("adapter_test.go does not wire %s", want)
		}
	}
}

// TestAdapterFakeChildFileSignals exercises the compiled fake adapter child
// through the same ready/term file signals the adapter tests use, and checks
// both are regular files rather than named pipes.
func TestAdapterFakeChildFileSignals(t *testing.T) {
	ready := newRouteSignal(t, "ready.signal")
	term := newRouteSignal(t, "term.signal")
	cmd := exec.Command(fakeAdapterExe(t))
	cmd.Env = append(os.Environ(),
		fakeAdapterEnv+"=1",
		"TEST_SIGNAL_FILE="+ready.path,
		"TEST_SIGNAL_TEXT=ready",
		"TEST_TERM_FILE="+term.path,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake adapter: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
	})

	readyText := waitAdapterFileSignal(t, ready.path, exited)
	if strings.TrimSpace(readyText) != "ready" {
		t.Fatalf("readiness signal = %q, want ready", readyText)
	}
	assertRegularSignalFile(t, ready.path)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal fake adapter: %v", err)
	}
	termText := waitAdapterFileSignal(t, term.path, exited)
	if strings.TrimSpace(termText) != "term" {
		t.Fatalf("termination signal = %q, want term", termText)
	}
	assertRegularSignalFile(t, term.path)
}

func waitAdapterFileSignal(t *testing.T, path string, exited <-chan error) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && len(data) > 0 {
			return string(data)
		}
		select {
		case err := <-exited:
			t.Fatalf("fake adapter exited before writing signal %s: %v", path, err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for signal %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertRegularSignalFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat signal %s: %v", path, err)
	}
	if info.Mode()&os.ModeNamedPipe != 0 {
		t.Fatalf("signal %s is a FIFO; use a regular-file signal", path)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("signal %s mode = %v, want regular file", path, info.Mode())
	}
}
