package cli

import (
	"os"
	"path/filepath"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/daemonclient"
)

// serve is `ccmorph serve`: delegates to gatewayd.ServeIO.
func (flow *verbCLI) serve(args []string) int {
	return gatewayd.ServeIO(flow.env.dir, flow.env.profileDirs, filepath.Join(flow.env.libexec, "ccmorph-core"), Version, args, os.Stdout, os.Stderr, nil)
}

// probeDaemon is the daemon /health probe seam (daemonclient.ProbeDaemonHealth over
// daemon.sock); tests answer it without binding a socket.
var probeDaemon = daemonclient.ProbeDaemonHealth

// daemonBinaryOutdated reports whether the daemon behind a /health answer runs
// an older ccmorph than the operator has on disk.
func daemonBinaryOutdated(h daemonclient.DaemonHealth, clientID string) bool {
	return h.Outdated || bridge.IsCoreIdentityOlder(h.Binary, clientID)
}
