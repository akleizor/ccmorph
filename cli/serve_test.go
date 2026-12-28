package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/util/daemonclient"
)

// fakeDaemonExec returns a POSIX sh snippet that delegates `ccmorph-core daemon`
// invocations to tests/fake_daemon.py so shell-script test doubles exercise the
// real production daemon.sock /lease protocol, and registers t.Cleanup to drain
// the test daemon before t.TempDir() tears down.
func fakeDaemonExec(t *testing.T, stateDir string) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	script := filepath.Join(filepath.Dir(filepath.Dir(thisFile)), "tests", "fake_daemon.py")
	t.Cleanup(func() {
		sock := daemonclient.DaemonSocketPath(stateDir)
		_ = daemonclient.SendDaemonDrain(sock)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(sock); os.IsNotExist(err) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return "if [ \"$1\" = daemon ]; then shift; exec python3 " + shellQuote(script) + " \"$0\" " + shellQuote("ver:"+Version) + " \"$@\"; fi\n"
}

type daemonServer struct {
	*gatewayd.Server
	startInst func(adapter.InstanceOptions) (*adapter.Instance, error)
}

func newDaemonServer(stateDir, profileDirs string, supervised bool, logf func(string, ...any)) *daemonServer {
	d := &daemonServer{}
	d.Server = gatewayd.NewServer(gatewayd.ServerConfig{
		StateDir: stateDir, ProfileDirs: profileDirs, Supervised: supervised, Logf: logf,
		StartInst: func(opts adapter.InstanceOptions) (*adapter.Instance, error) {
			if d.startInst != nil {
				return d.startInst(opts)
			}
			return adapter.StartInstance(opts)
		},
	})
	return d
}

func (d *daemonServer) acquireProfile(name, model, role string, launcherPID int) (uint64, string, error) {
	return d.Server.AcquireProfile(name, model, role, launcherPID)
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
