package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/paths"
)

func TestAddSubSignalHelper(t *testing.T) {
	if os.Getenv("CCMORPH_TEST_ADD_SUB_SIGNAL") != "1" {
		return
	}
	env := fromEnv()
	os.Exit((&addWizard{env: env.runtimeEnv()}).addSub("subsig"))
}

func TestAddSubRollsBackAndKillsChildOnSignals(t *testing.T) {
	phases := []string{"logout", "status"}
	signals := []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT}
	for _, phase := range phases {
		for _, sig := range signals {
			t.Run(phase+"-"+sig.String(), func(t *testing.T) {
				root := t.TempDir()
				home := filepath.Join(root, "home")
				binDir := filepath.Join(root, "bin")
				stateDir := filepath.Join(root, "state")
				profilesDir := filepath.Join(stateDir, "profiles")
				for _, d := range []string{home, binDir, stateDir} {
					if err := os.MkdirAll(d, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				readyFile := filepath.Join(root, "claude.pid")
				fakeClaude := filepath.Join(binDir, "claude")
				script := "#!/bin/sh\n" +
					"if [ \"$1\" = auth ] && [ \"$2\" = " + strconv.Quote(phase) + " ]; then\n" +
					"  echo $$ > " + strconv.Quote(readyFile) + "\n" +
					"  exec sleep 300\n" +
					"fi\n" +
					"exit 0\n"
				if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}

				var stderr lockedBuffer
				cmd := exec.Command(os.Args[0], "-test.run=^TestAddSubSignalHelper$")
				cmd.Stderr = &stderr
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				cmd.Env = append(os.Environ(),
					"CCMORPH_TEST_ADD_SUB_SIGNAL=1",
					"HOME="+home,
					"_CCMORPH_DIR="+stateDir,
					"_CCMORPH_PROFILE_DIRS="+profilesDir,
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
				if err := syscall.Kill(cmd.Process.Pid, sig); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					if err == nil {
						t.Fatalf("expected non-zero exit on %s/%v", phase, sig)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("addSub hung during %s after %v: %s", phase, sig, stderr.String())
				}

				assertProcessGone(t, childPID, "claude auth "+phase)
				for _, path := range []string{
					filepath.Join(profilesDir, "subsig"),
					filepath.Join(stateDir, "subsig.conf"),
					filepath.Join(profilesDir, ".live.subsig"),
				} {
					if paths.Lexists(path) {
						t.Fatalf("half-made state left behind after %s/%v: %s", phase, sig, path)
					}
				}
			})
		}
	}
}
