package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRawInputSignalRestoreHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_UI_RAW_SIGNAL") != "1" {
		return
	}
	readyFile := os.Getenv("CCMORPH_TEST_READY_FILE")
	restore, err := rawTTY(os.Stdin)
	if err != nil {
		os.Exit(2)
	}

	sigs, stop := watchInputSignals()
	_ = os.WriteFile(readyFile, []byte("ready\n"), 0o600)
	_, rc := readKeyLine(readKeys(), sigs, false, os.Stderr)
	restore()
	stop()
	os.Exit(rc)
}

func TestRawInputRestoresPTYTermiosOnAllFourSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			master, slave, err := openTestPTY()
			if err != nil {
				t.Skipf("openTestPTY unavailable: %v", err)
			}
			defer master.Close()
			defer slave.Close()

			before, err := ioctlTermios(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			if before.Lflag&(syscall.ICANON|syscall.ECHO) != (syscall.ICANON | syscall.ECHO) {
				before.Lflag |= syscall.ICANON | syscall.ECHO
				if err := setTermios(int(slave.Fd()), &before); err != nil {
					t.Fatal(err)
				}
			}

			readyFile := filepath.Join(t.TempDir(), "ready")
			cmd := exec.Command(os.Args[0], "-test.run=^TestRawInputSignalRestoreHelper$")
			cmd.Stdin = slave
			cmd.Stdout = slave
			cmd.Stderr = slave
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_UI_RAW_SIGNAL=1",
				"CCMORPH_TEST_READY_FILE="+readyFile,
			)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			reaped := make(chan struct{})
			go func() {
				defer close(reaped)
				done <- cmd.Wait()
			}()
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-reaped
			})

			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(readyFile); err == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if _, err := os.Stat(readyFile); err != nil {
				t.Fatalf("raw input helper did not become ready: %v", err)
			}

			// Confirm the child actually entered raw mode before sending the signal.
			during, err := ioctlTermios(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			if during.Lflag&(syscall.ICANON|syscall.ECHO) != 0 {
				t.Fatalf("expected raw mode during prompt, got Lflag=%#x", during.Lflag)
			}

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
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

			after, err := ioctlTermios(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			if after.Lflag&(syscall.ICANON|syscall.ECHO) != (syscall.ICANON | syscall.ECHO) {
				t.Fatalf("PTY left in raw mode after %v: Lflag=%#x (want ICANON|ECHO restored)", sig, after.Lflag)
			}
		})
	}
}
