package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func termiosOf(t *testing.T, f *os.File) syscall.Termios {
	t.Helper()
	ts, err := ioctlTermios(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestRawInputSignalRestoreHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_UI_RAW_SIGNAL") != "1" {
		return
	}
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	sigs, stop := proc.WatchTermSignals()
	_ = os.WriteFile(os.Getenv("CCMORPH_TEST_READY_FILE"), []byte("ready\n"), 0o600)
	_, rc := readKeyLine(readKeys(), sigs, false, os.Stderr)
	restore()
	stop()
	os.Exit(rc)
}

func TestRawInputRestoresPTYTermiosOnAllFourSignals(t *testing.T) {
	const raw = syscall.ICANON | syscall.ECHO
	for _, sig := range proc.TermSignals() {
		t.Run(sig.String(), func(t *testing.T) {
			master, slave, err := openTestPTY()
			if err != nil {
				t.Skipf("openTestPTY unavailable: %v", err)
			}
			defer master.Close()
			defer slave.Close()
			if before := termiosOf(t, slave); before.Lflag&raw != raw {
				before.Lflag |= raw
				if err := setTermios(int(slave.Fd()), &before); err != nil {
					t.Fatal(err)
				}
			}
			ready := filepath.Join(t.TempDir(), "ready")
			cmd := exec.Command(os.Args[0], "-test.run=^TestRawInputSignalRestoreHelper$")
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.Env = append(os.Environ(), "CCMORPH_TEST_UI_RAW_SIGNAL=1", "CCMORPH_TEST_READY_FILE="+ready)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done, reaped := make(chan error, 1), make(chan struct{})
			go func() { defer close(reaped); done <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-reaped })
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(ready); err == nil {
					break
				} else if !time.Now().Before(deadline) {
					t.Fatalf("raw input helper did not become ready: %v", err)
				}
			}
			if during := termiosOf(t, slave); during.Lflag&raw != 0 {
				t.Fatalf("expected raw mode during prompt, got Lflag=%#x", during.Lflag)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("expected non-zero exit on %v", sig)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("raw input helper hung after %v", sig)
			}
			if after := termiosOf(t, slave); after.Lflag&raw != raw {
				t.Fatalf("PTY left in raw mode after %v: Lflag=%#x (want ICANON|ECHO restored)", sig, after.Lflag)
			}
		})
	}
}
