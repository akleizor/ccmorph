package rc

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

func TestResolveRouteSignalHelper(t *testing.T) {
	if core := os.Getenv("CCMORPH_TEST_RC_SIGNAL_CORE"); core != "" {
		ctx, stop := launcherSignalContext()
		defer stop()
		if _, err := (&EnvSession{CorePath: core}).ResolveRoute(ctx, "p"); err == nil || ctx.Err() != context.Canceled {
			t.Fatalf("ResolveRoute err=%v ctx=%v; want signal cancel", err, ctx.Err())
		}
	}
}

func TestResolveRouteCleansUpChildProcessGroupOnSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(sig.String(), func(t *testing.T) {
			var out bytes.Buffer
			must := func(err error) {
				if err != nil {
					t.Fatalf("%v\n%s", err, &out)
				}
			}
			root := t.TempDir()
			pids, core := filepath.Join(root, "pids"), filepath.Join(root, "fake-core")
			must(os.WriteFile(core, []byte(fmt.Sprintf("#!/bin/sh\nsleep 300 &\necho $! $$ > %q\nwait\n", pids)), 0o700))
			cmd := exec.Command(os.Args[0], "-test.run=^TestResolveRouteSignalHelper$")
			cmd.Env, cmd.Stdout, cmd.Stderr = []string{"HOME=" + root, "PATH=" + os.Getenv("PATH"), "CCMORPH_TEST_RC_SIGNAL_CORE=" + core}, &out, &out
			must(cmd.Start())
			done, reaped := make(chan error, 1), make(chan struct{})
			go func() { defer close(reaped); done <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-reaped })
			var childPID, corePID int
			if n, _ := fmt.Sscanf(string(routeWaitFile(t, pids, hostGrace)), "%d %d", &childPID, &corePID); n != 2 || corePID <= 0 || childPID <= 0 {
				t.Fatalf("invalid PIDs core=%d child=%d\n%s", corePID, childPID, &out)
			}
			must(syscall.Kill(cmd.Process.Pid, sig))
			select {
			case err := <-done:
				must(err)
			case <-time.After(hostGrace):
				t.Fatalf("ResolveRoute hung after %v", sig)
			}
			gctx, gcancel := context.WithTimeout(context.Background(), proxyStopGrace)
			defer gcancel()
			for label, pid := range map[string]int{"fake ccmorph-core": corePID, "fake bridge child": childPID} {
				if err := pollUntil(gctx, nil, func() (bool, error) { return proc.Probe(pid) == proc.Gone, nil }); err != nil {
					_ = syscall.Kill(pid, syscall.SIGKILL)
					t.Errorf("%s pid %d still alive after %v", label, pid, sig)
				}
			}
		})
	}
}
