package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	pidstate "github.com/akleizor/ccmorph/util/proc"
)

func TestServeExternalTranslatorEarlySignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ADAPTER_EARLY_SIGNAL") != "1" {
		return
	}
	run := &adapterRun{exitCh: make(chan int, 1)}
	defer run.runCleanups()
	done := make(chan int, 1)
	go func() {
		a := &cliArgs{profile: "p", reserved: -1}
		spec := inProcessSpec{
			rows:          []Row{{Model: "m1", Dialect: "openai"}},
			usable:        []Row{{Model: "m1", Dialect: "openai"}},
			upstream:      "https://api.example.invalid",
			key:           "sk-test-secret",
			routeIdentity: "id-1",
		}
		done <- run.serveExternalTranslator(a, spec)
	}()
	select {
	case <-done:
	case <-run.exitCh:
	}
}

func TestServeExternalTranslatorCleansUpBeforeShimOnAllFourSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			root := t.TempDir()
			tmpRoot := filepath.Join(root, "tmp")
			if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			readyFile := filepath.Join(root, "translator.pid")
			fakeTranslator := filepath.Join(root, "fake-translator")
			script := "#!/bin/sh\n" +
				"echo $$ > " + strconv.Quote(readyFile) + "\n" +
				"exec sleep 300\n"
			if err := os.WriteFile(fakeTranslator, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(os.Args[0], "-test.run=^TestServeExternalTranslatorEarlySignalHelper$")
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_ADAPTER_EARLY_SIGNAL=1",
				"CCMORPH_TRANSLATOR="+fakeTranslator,
				"TMPDIR="+tmpRoot,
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
			var childPID int
			for time.Now().Before(deadline) {
				if raw, err := os.ReadFile(readyFile); err == nil {
					if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 {
						childPID = pid
						break
					}
				}
				time.Sleep(20 * time.Millisecond)
			}
			if childPID == 0 {
				t.Fatalf("fake translator never became ready")
			}

			if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("adapter hung after %v before shim started", sig)
			}

			entries, err := os.ReadDir(tmpRoot)
			if err != nil {
				t.Fatal(err)
			}
			var leaked []string
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "ccmorph-adapter-") {
					leaked = append(leaked, e.Name())
				}
			}
			if len(leaked) != 0 {
				t.Fatalf("adapter temp state leaked after %v: %v", sig, leaked)
			}
			goneDeadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(goneDeadline) {
				if pidstate.Probe(childPID) == pidstate.Gone {
					return
				}
				time.Sleep(25 * time.Millisecond)
			}
			_ = syscall.Kill(childPID, syscall.SIGKILL)
			t.Fatalf("translator child pid %d survived %v", childPID, sig)
		})
	}
}
