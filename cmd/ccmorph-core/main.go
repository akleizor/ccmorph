// Command ccmorph-core is ccmorph's compiled core: one binary whose first word
// picks the command, from the table below.
package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/cli"
	"github.com/akleizor/ccmorph/cli/gatewayd"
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
	extra := make(map[string]util.Verb, len(agentproxy.RCVerbs)+1)
	extra["bridge-start"] = bridge.BridgeStartVerb
	maps.Copy(extra, agentproxy.RCVerbs)
	return extra
}

// commands is every first word the core answers to; the usage line is built
// from it, so a new command is listed once. Each runs on the words after its
// name and does not return.
var commands = map[string]func(args []string){
	"translator": func(a []string) { os.Exit(translator.Main(a, adapter.WatchChild)) },
	"adapter":    func(a []string) { cli.ApplyLocal(os.Stderr); os.Exit(adapter.Main(a)) },
	"daemon":     func(a []string) { cli.ApplyLocal(os.Stderr); os.Exit(gatewayd.RunDaemon(a)) },
	// The native RC commands share the same entrypoints with their symlink names.
	"rc":       func(a []string) { cli.ApplyLocal(os.Stderr); os.Exit(rc.Main(a, os.Stdout, os.Stderr)) },
	"rc-hosts": func(a []string) { cli.ApplyLocal(os.Stderr); os.Exit(rc.HostsMain(a, os.Stdout, os.Stderr)) },
	// The Remote Control edge's proxy.
	"edge-proxy": func(a []string) { cli.ApplyLocal(os.Stderr); os.Exit(agentproxy.EdgeMain(a, os.Stdout, os.Stderr)) },
	// internal: outlives a SIGKILLed adapter to stop its children
	"tether":           func(a []string) { os.Exit(adapter.Tether(a)) },
	"settings-compose": func(a []string) { os.Exit(settingscompose.Main(a, os.Stderr)) },
	// `ccmorph run`: the launch and relaunch loop
	"launch": func(a []string) { os.Exit(cli.Main(a)) },
	// the command itself, for a caller that reaches the core by path: bin/ccmorph
	// is the same program, and the first word is what it would be under that name
	"ccmorph": func(a []string) { os.Exit(cli.Entry(a, os.Stderr)) },
	// the `ccmorph` verbs that run in the core
	"cli": func(a []string) { os.Exit(cli.Verb(a)) },
	// internal: install.sh's local path hands the installer source root and platform here
	"install": func(a []string) { os.Exit(cli.InstallMain(a, os.Stdin, os.Stdout, os.Stderr)) },
	"util":    func(a []string) { os.Exit(util.MainWithVerbs(a, os.Stdin, os.Stdout, os.Stderr, extraUtilVerbs())) },
	// the Stop hook: rows from the client's own transcript
	"usage-row":     func(a []string) { os.Exit(shim.UsageRowMain(a, os.Stdin)) },
	"usage-compact": func(a []string) { os.Exit(shim.UsageCompactMain(a, os.Stdout, os.Stderr)) },
	// the stock shim; argv shifts so shim.Main sees `<port> <target>` or report|outcome
	"shim": func(a []string) {
		os.Args = append([]string{os.Args[0] + " shim"}, a...)
		h, err := quirks.FromEnv()
		if err != nil {
			fmt.Fprintln(os.Stderr, "shim:", err)
			os.Exit(1)
		}
		os.Exit(shim.Main(h))
	},
	"quota": func(a []string) { os.Exit(quota.Main(a, os.Stdin, os.Stdout, os.Stderr)) },
	// the ccusage export of the receipt store; share/usage-export execs it
	"usage-export": func(a []string) { os.Exit(quota.ExportMain(a, os.Stdout, os.Stderr)) },
}

func usage() string {
	return "usage: ccmorph-core " + strings.Join(slices.Sorted(maps.Keys(commands)), "|") + " ..."
}

func main() {
	wireRuntime()
	defer func() {
		if r := recover(); r != nil {
			if err, ok := r.(error); ok && errors.Is(err, paths.ErrNoHome) {
				fmt.Fprintln(os.Stderr, err.Error())
				os.Exit(1)
			}
			panic(r)
		}
	}()
	// bin/ccmorph is a link to this binary: under that name it is the command.
	switch filepath.Base(os.Args[0]) {
	case "ccmorph":
		os.Exit(cli.Entry(os.Args[1:], os.Stderr))
	case "ccmorph-rc":
		commands["rc"](os.Args[1:])
	case "ccmorph-rc-hosts":
		commands["rc-hosts"](os.Args[1:])
	}
	// The core answers its own version, whatever name it was run under: the
	// installer reads it from this path, with no lib/ or command in place yet.
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-v" || os.Args[1] == "-V" || os.Args[1] == "version") {
		fmt.Println("ccmorph " + cli.Version)
		os.Exit(0)
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage())
		os.Exit(2)
	}
	run, ok := commands[os.Args[1]]
	if !ok {
		fmt.Fprintf(os.Stderr, "ccmorph-core: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
	run(os.Args[2:])
}
