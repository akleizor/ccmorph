// Command ccmorph-core is ccmorph's compiled core: one binary whose first word
// picks the command, from the table below.
package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/cli"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/quirks"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/rc"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/translator"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

// wireRuntime installs cross-layer runtime hooks explicitly at process startup
// rather than via package init() side effects.
func wireRuntime() {
	bridge.SetCoreVersion(cli.Version)
	bridge.SetGatewayHooks(adapter.GatewayHooks())
}

// extraUtilVerbs returns the `util <verb>` handlers owned by layers above util
// (bridge-start and the Remote Control edge verbs). Passing them explicitly to
// util.MainWithVerbs keeps util generic and avoids global verb mutation.
func extraUtilVerbs() map[string]util.Verb {
	extra := make(map[string]util.Verb, len(agentproxy.RCVerbs)+2)
	extra["bridge-start"] = bridge.BridgeStartVerb
	extra["claude-session"] = ops.ClaudeSessionVerb
	maps.Copy(extra, agentproxy.RCVerbs)
	return extra
}

// commands is every first word the core answers to; the usage line is built
// from it, so a new command is listed once. Each runs on the words after its
// name and returns its exit status.
var commands = map[string]func(args []string) int{
	"translator": func(a []string) int { return translator.Main(a, adapter.WatchChild) },
	"adapter":    func(a []string) int { cli.ApplyLocal(os.Stderr); return adapter.Main(a) },
	"daemon":     func(a []string) int { cli.ApplyLocal(os.Stderr); return gatewayd.RunDaemon(a) },
	// The native RC commands share the same entrypoints with their symlink names.
	"rc":       func(a []string) int { cli.ApplyLocal(os.Stderr); return rc.Main(a, os.Stdout, os.Stderr) },
	"rc-hosts": func(a []string) int { cli.ApplyLocal(os.Stderr); return rc.HostsMain(a, os.Stdout, os.Stderr) },
	// The Remote Control edge's proxy.
	"edge-proxy": func(a []string) int { cli.ApplyLocal(os.Stderr); return agentproxy.EdgeMain(a, os.Stdout, os.Stderr) },
	// internal: outlives a SIGKILLed adapter to stop its children
	"tether":           func(a []string) int { return adapter.Tether(a) },
	"settings-compose": func(a []string) int { return settingscompose.Main(a, os.Stderr) },
	// `ccmorph run`: the launch and relaunch loop
	"launch": func(a []string) int { return cli.Main(a) },
	// the command itself, for a caller that reaches the core by path: bin/ccmorph
	// is the same program, and the first word is what it would be under that name
	"ccmorph": func(a []string) int { return cli.Entry(a, os.Stderr) },
	// the `ccmorph` verbs that run in the core
	"cli": func(a []string) int { return cli.Verb(a) },
	// internal: install.sh's local path hands the installer source root and platform here
	"install": func(a []string) int { return cli.InstallMain(a, os.Stdin, os.Stdout, os.Stderr) },
	"util":    func(a []string) int { return util.MainWithVerbs(a, os.Stdin, os.Stdout, os.Stderr, extraUtilVerbs()) },
	// the Stop hook: rows from the client's own transcript
	"usage-row":     func(a []string) int { return shim.UsageRowMain(a, os.Stdin) },
	"usage-compact": func(a []string) int { return shim.UsageCompactMain(a, os.Stdout, os.Stderr) },
	// the stock shim; argv shifts so shim.Main sees `<port> <target>` or report|outcome
	"shim":  func(a []string) int { return shimRun(a, os.Stderr) },
	"quota": func(a []string) int { return quota.Main(a, os.Stdin, os.Stdout, os.Stderr) },
	// the ccusage export of the receipt store; share/usage-export execs it
	"usage-export": func(a []string) int { return quota.ExportMain(a, os.Stdout, os.Stderr) },
}

func shimRun(args []string, errw io.Writer) int {
	h, err := quirks.FromEnv()
	if err != nil {
		fmt.Fprintln(errw, "shim:", err)
		return 1
	}
	argv := os.Args
	defer func() { os.Args = argv }()
	os.Args = append([]string{argv[0] + " shim"}, args...)
	return shim.Main(h)
}

func usage(cmds map[string]func([]string) int) string {
	return "usage: ccmorph-core " + strings.Join(slices.Sorted(maps.Keys(cmds)), "|") + " ..."
}

func main() {
	os.Exit(dispatchMain(os.Args, os.Stdout, os.Stderr, commands, cli.Entry))
}

func dispatchMain(argv []string, out, errw io.Writer, cmds map[string]func([]string) int, entry func([]string, io.Writer) int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok && errors.Is(err, paths.ErrNoHome) {
				fmt.Fprintln(errw, err.Error())
				code = 1
				return
			}
			panic(r)
		}
	}()
	wireRuntime()
	// The public commands are links to this binary.
	if len(argv) > 0 {
		switch filepath.Base(argv[0]) {
		case "ccmorph":
			return entry(argv[1:], errw)
		case "ccmorph-rc":
			return cmds["rc"](argv[1:])
		case "ccmorph-rc-hosts":
			return cmds["rc-hosts"](argv[1:])
		}
	}
	// The installer queries the core directly, before the public links exist.
	if len(argv) == 2 {
		switch argv[1] {
		case "--version", "-v", "-V", "version":
			fmt.Fprintln(out, "ccmorph "+cli.Version)
			return 0
		}
	}
	if len(argv) < 2 {
		fmt.Fprintln(errw, usage(cmds))
		return 2
	}
	run, ok := cmds[argv[1]]
	if !ok {
		fmt.Fprintf(errw, "ccmorph-core: unknown command %q\n", argv[1])
		return 2
	}
	return run(argv[2:])
}
