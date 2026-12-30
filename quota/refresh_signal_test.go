package quota

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util/proc"
)

type refreshTestDeadline struct {
	context.Context
	expired chan struct{}
}

func (d refreshTestDeadline) Done() <-chan struct{} { return d.expired }
func (d refreshTestDeadline) Err() error {
	select {
	case <-d.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func runRefreshCase(t *testing.T, sig syscall.Signal, mode string, want error) {
	t.Helper()
	mark := t.TempDir()
	bin := filepath.Join(mark, "bin")
	const script = "#!/bin/sh\nprintf '%s' \"$3\" > \"$CCM_M/conf\"\n[ \"$CCM_MODE\" = clean ] && exit 0\nif [ \"$CCM_MODE\" = ign ]; then trap '' TERM; else trap 'exit 143' TERM; fi\nsh -c 'trap \"\" TERM; printf \"%s\" \"$$\" > \"$CCM_M/gpid\"; exec sleep 300' &\nprintf '%s' \"$$\" > \"$CCM_M/cpid\"\nwait\n"
	if os.MkdirAll(bin, 0o755) != nil || os.WriteFile(filepath.Join(bin, "cliproxyapi"), []byte(script), 0o755) != nil {
		t.Fatal("install fake cliproxyapi failed")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CCM_M", mark)
	t.Setenv("CCM_MODE", mode)
	readMark := func(n string) string {
		b, _ := os.ReadFile(filepath.Join(mark, n))
		return strings.TrimSpace(string(b))
	}
	poll := func(what string, ok func() bool) {
		for d := time.Now().Add(5 * time.Second); !ok(); time.Sleep(15 * time.Millisecond) {
			if time.Now().After(d) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	t.Cleanup(func() {
		for _, n := range []string{"cpid", "gpid"} {
			if pid, err := strconv.Atoi(readMark(n)); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	ctx, expired, errCh := t.Context(), make(chan struct{}), make(chan error, 1)
	if sig == 0 {
		ctx = refreshTestDeadline{Context: ctx, expired: expired}
	}
	go func() { errCh <- refreshAuthDir(ctx, filepath.Join(mark, "auth", "codex")) }()
	var pids []int
	if sig >= 0 {
		for _, n := range []string{"gpid", "cpid"} {
			poll(n, func() bool { return readMark(n) != "" })
			pid, err := strconv.Atoi(readMark(n))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid %s PID: %v", n, err)
			}
			pids = append(pids, pid)
		}
		if sig == 0 {
			close(expired)
		} else if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-errCh:
		if !errors.Is(err, want) {
			t.Fatalf("refreshAuthDir = %v, want %v", err, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("refreshAuthDir did not return after %v", sig)
	}
	if fi, err := os.Stat(filepath.Dir(readMark("conf"))); !os.IsNotExist(err) {
		t.Fatalf("temp dir survived: %v (%v)", fi, err)
	}
	for _, pid := range pids {
		poll("pid gone", func() bool { return proc.Probe(pid) == proc.Gone })
	}
}

func TestRefreshSignalsTimeoutAndSuccess(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		t.Run(strings.TrimPrefix(sig.String(), "signal: "), func(t *testing.T) { runRefreshCase(t, sig, "", context.Canceled) })
	}
	t.Run("Timeout", func(t *testing.T) { runRefreshCase(t, 0, "ign", context.DeadlineExceeded) })
	t.Run("Success", func(t *testing.T) { runRefreshCase(t, -1, "clean", nil) })
}
