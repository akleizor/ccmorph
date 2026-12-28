package cli

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/gatewayd"
)

type daemonServer struct {
	*gatewayd.Server
	startInst func(adapter.InstanceOptions) (*adapter.Instance, error)
}

func newDaemonServer(stateDir, profileDirs string, supervised bool, logf func(string, ...any)) *daemonServer {
	return &daemonServer{Server: gatewayd.NewServer(stateDir, profileDirs, supervised, logf)}
}

func (d *daemonServer) StartControl() error {
	if d.startInst != nil {
		d.Server.SetStartInst(d.startInst)
	}
	return d.Server.StartControl()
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
