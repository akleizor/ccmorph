package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/util/daemonclient"
	"github.com/akleizor/ccmorph/util/paths"
)

// fakeDaemonExec returns a POSIX sh snippet that delegates `ccmorph --internal daemon`
// invocations to tests/fake_daemon.py so shell-script test doubles exercise the
// real production daemon.sock /lease protocol, and registers t.Cleanup to drain
// and reap every spawned test daemon before t.TempDir() tears down.
func fakeDaemonExec(t *testing.T, stateDir string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	script := filepath.Join(filepath.Dir(filepath.Dir(thisFile)), "tests", "fake_daemon.py")
	pidFile := filepath.Join(t.TempDir(), "fake-daemon.pids")
	t.Cleanup(func() {
		sock := daemonclient.DaemonSocketPath(stateDir)
		_ = daemonclient.SendDaemonDrain(sock)
		pids := readRecordedPIDs(pidFile)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sock); os.IsNotExist(err) && allPIDsGone(pids) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		killDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(killDeadline) && !allPIDsGone(pids) {
			time.Sleep(10 * time.Millisecond)
		}
	})
	return "if [ \"$1\" = --internal ] && [ \"$2\" = daemon ]; then shift 2; printf '%s\\n' \"$$\" >> " + paths.ShellSingleQuote(pidFile) + "; exec python3 " + paths.ShellSingleQuote(script) + " \"$0\" " + paths.ShellSingleQuote("ver:"+Version) + " \"$@\"; fi\n"
}

func readRecordedPIDs(path string) []int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Fields(string(raw)) {
		if pid, err := strconv.Atoi(line); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

func allPIDsGone(pids []int) bool {
	for _, pid := range pids {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			return false
		}
	}
	return true
}

type daemonServer struct {
	*gatewayd.Server
	startInst func(adapter.InstanceOptions) (*adapter.Instance, error)
}

func newDaemonServer(stateDir, profileDirs string, supervised bool, logf func(string, ...any)) *daemonServer {
	d := &daemonServer{}
	d.Server = gatewayd.NewServer(gatewayd.ServerConfig{
		StateDir: stateDir, ProfileDirs: profileDirs, Supervised: supervised, Logf: logf,
		StartInst: func(ctx context.Context, opts adapter.InstanceOptions) (*adapter.Instance, error) {
			if d.startInst != nil {
				return d.startInst(opts)
			}
			return adapter.StartInstance(ctx, opts)
		},
	})
	return d
}

func (d *daemonServer) acquireProfile(name, model, role string, launcherPID int) (uint64, string, error) {
	return d.Server.AcquireProfile(context.Background(), name, model, role, launcherPID)
}

func (d *daemonServer) releaseLease(id uint64) {
	d.Server.ReleaseLease(id)
}

func staleIdentity(t *testing.T, id string) string {
	t.Helper()
	parts := strings.Split(id, "|")
	if len(parts) != 3 {
		t.Fatalf("unexpected core identity %q", id)
	}
	return parts[0] + "|" + strconv.FormatInt(time.Now().Add(-time.Hour).UnixNano(), 10) + "|" + parts[2]
}
