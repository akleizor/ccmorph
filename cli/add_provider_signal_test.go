package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProviderLoginSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_PROVIDER_LOGIN_SIGNAL") != "1" {
		return
	}
	dir := os.Getenv("CCMORPH_DIR")
	env := &runtimeEnv{
		dir:         dir,
		profileDirs: filepath.Join(dir, "profiles"),
	}
	ok := (&addWizard{env: env}).providerLogin("p", "codex")
	if ok {
		os.Exit(0)
	}
	os.Exit(1)
}

func TestProviderLoginCleansUpTempDirAndChildOnSignals(t *testing.T) {
	cases := []struct {
		name  string
		sig   syscall.Signal
		group bool
	}{
		{"direct-SIGTERM", syscall.SIGTERM, false},
		{"direct-SIGINT", syscall.SIGINT, false},
		{"direct-SIGHUP", syscall.SIGHUP, false},
		{"direct-SIGQUIT", syscall.SIGQUIT, false},
		{"group-SIGINT", syscall.SIGINT, true},
		{"group-SIGTERM", syscall.SIGTERM, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binDir := filepath.Join(root, "bin")
			stateDir := filepath.Join(root, "state")
			tmpRoot := filepath.Join(root, "tmp")
			for _, d := range []string{binDir, stateDir, tmpRoot} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			readyFile := filepath.Join(root, "login.pid")
			fakeClip := filepath.Join(binDir, "cliproxyapi")
			script := "#!/bin/sh\n" +
				"echo $$ > " + strconv.Quote(readyFile) + "\n" +
				"exec sleep 300\n"
			if err := os.WriteFile(fakeClip, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}

			var stderr lockedBuffer
			cmd := exec.Command(os.Args[0], "-test.run=^TestProviderLoginSignalHelper$")
			cmd.Stderr = &stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Env = append(os.Environ(),
				"CCMORPH_TEST_PROVIDER_LOGIN_SIGNAL=1",
				"CCMORPH_DIR="+stateDir,
				"TMPDIR="+tmpRoot,
				"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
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
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-reaped
			})

			childPID := waitForPIDFile(t, readyFile, done, &stderr)

			target := cmd.Process.Pid
			if tc.group {
				target = -cmd.Process.Pid
			}
			if err := syscall.Kill(target, tc.sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatalf("expected non-zero exit on %s", tc.name)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("providerLogin hung after %s: %s", tc.name, stderr.String())
			}

			entries, err := os.ReadDir(tmpRoot)
			if err != nil {
				t.Fatal(err)
			}
			var leaked []string
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "ccmorph-login-") {
					leaked = append(leaked, e.Name())
				}
			}
			if len(leaked) != 0 {
				t.Fatalf("login temp dir leaked after %s: %v", tc.name, leaked)
			}
			assertProcessGone(t, childPID, "login child "+tc.name)
		})
	}
}
