package cli

// Env, route-env, installer and argument-separator helpers: what may lead a
// run as a Claude Code option (runFlag) and where run's own `--` sits
// (runSeparator), the Claude subcommand scan the launcher answers for the
// shell, `_env` and `_route_env` with the handle `_route_stop` retires, the
// package instructions for update and uninstall.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/budget"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// documentedShorts are Claude Code's short options, for the runs where its help
// cannot be read (a stub, an install that answers nothing).
var documentedShorts = []string{"-c", "-d", "-h", "-n", "-p", "-r", "-v", "-w"}

// claudeSyntax reads and caches the installed CLI grammar for one invocation.
type claudeSyntax struct{ help *string }

// claudeHelp is the installed claude's --help, read once for the verb and arity tables.
func (l *claudeSyntax) claudeHelp() string {
	if l.help != nil {
		return *l.help
	}
	ctx, cancel := context.WithTimeout(context.Background(), quickProbeTimeout)
	defer cancel()
	cmd := proc.BoundedCmd(ctx, "claude", "--help")
	cmd.Env = budget.WithoutTicketBudget(cmd.Environ())
	help, _ := cmd.Output()
	if cmd.Process != nil {
		proc.DrainGroup(cmd.Process.Pid, 0)
	}
	text := string(help)
	l.help = &text
	return text
}

// claudeArity is the option arity table the argv walkers read, from claudeHelp.
func (l *claudeSyntax) claudeArity() map[string]string { return claudeOptArities(l.claudeHelp()) }

// runFlag reports whether word may lead a run as an option of Claude Code's,
// rather than being read as a profile name. A long option is Claude's and passes
// through untouched (INTENT promise 6), and so is a lone "-". A short word is
// Claude's when its first letter is one of Claude's short options, from its help
// or the documented list: Claude reads the rest as that option's value (-nTitle)
// or as more of its flags (-pc). Any other short word, -x among them, can only be
// a name typed with a leading hyphen (#373).
func (l *claudeSyntax) runFlag(word string) bool {
	if len(word) < 2 || word[0] != '-' || word[1] == '-' {
		return true
	}
	short := word[:2]
	if slices.Contains(documentedShorts, short) {
		return true
	}
	return l.claudeArity()[short] != ""
}

// runSeparator is the index of run's own `--`, or -1.
func runSeparator(args []string) int {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--":
			return i
		case a == "-i" || a == "--interactive" || strings.HasPrefix(a, "--model=") || strings.HasPrefix(a, "--effort="):
		case a == "--model" || a == "--effort":
			i++
		default:
			return -1
		}
	}
	return -1
}

func (l *claudeSyntax) isClaudeSubcommand(word string) bool {
	if word == "" || ownVerbs()[word] {
		return false
	}
	return slices.Contains(claudeVerbs(l.claudeHelp()), word)
}

// hasClaudeSubcommand skips options and their values and reports whether the
// first positional argument names a Claude Code subcommand.
func (l *claudeSyntax) hasClaudeSubcommand(args []string) bool {
	var arity map[string]string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return false
		case a == "-i" || a == "--interactive" || a == "--dangerously-skip-permissions" || a == "--allow-dangerously-skip-permissions":
			continue
		case a == "-p" || a == "--print" || strings.HasPrefix(a, "--print="):
			return false
		case len(a) > 1 && a[0] == '-':
			span := claudeOptionSpan(l, &arity, args[i:])
			if span == 0 {
				return false
			}
			i += span - 1
			continue
		}
		return l.isClaudeSubcommand(a)
	}
	return false
}

// claudeOptionSpan returns how many arguments the option consumes, or zero
// for an unrecognized option. Read Claude's arity only when a flag needs it.
func claudeOptionSpan(l *claudeSyntax, arity *map[string]string, args []string) int {
	if *arity == nil {
		*arity = l.claudeArity()
	}
	a := args[0]
	opt := a
	if strings.HasPrefix(a, "--") {
		opt, _, _ = strings.Cut(a, "=")
	}
	kind := (*arity)[opt]
	if kind == "" {
		return 0
	}
	if !strings.Contains(a, "=") && len(args) > 1 {
		if next := args[1]; kind == "value" || (kind == "optional" && next != "" && !strings.HasPrefix(next, "-")) {
			return 2
		}
	}
	return 1
}

// envVerb is `ccmorph _env <profile>`: provision the profile and print the
// launch env profileEnvironment builds — the removed-key notices it raises
// are dropped here, the env is the answer a script reads; the launch prints
// them where a person sees them.
func (l *launchController) envVerb(args []string) int {
	return l.runWithSignals(func() int { return l.envVerbBody(args) })
}

func (l *launchController) envVerbBody(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if !profile.ValidName(name) {
		return 1
	}
	if !l.env.exists(name) {
		fmt.Fprintln(os.Stderr, "ccmorph: unknown profile '"+name+"'")
		return 1
	}
	env, ok := l.session.profileEnvironment(name, func(string) {})
	if !ok {
		return 1
	}
	if len(env) > 0 {
		fmt.Println(strings.Join(env, "\n"))
	}
	return 0
}

// routeEnv is `ccmorph _route_env <profile>`: _env, plus the profile's shared
// bridge and the handle that retires it. The route joins the bridge a session
// of the profile runs, or starts it as the shared one — a second, private
// bridge on the same auth dir would spend the single-use refresh token twice
// and sign the profile out (#300). This process exits with the env, so a
// holder process owns the route's use of the bridge until the route retires:
// without it, the last session out or a sibling route's retirement would stop
// the bridge under a live route. A hold that never lands refuses the route
// outright rather than leave it unprotected.
func (l *launchController) routeEnv(args []string) int {
	return l.runWithSignals(func() int { return l.routeEnvBody(args) })
}

func (l *launchController) routeEnvBody(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if !profile.ValidName(name) {
		return 1
	}
	if !l.env.exists(name) {
		fmt.Fprintln(os.Stderr, "ccmorph: unknown profile '"+name+"'")
		return 1
	}
	f, ok := l.env.profiles.read(name)
	if !ok {
		return 1
	}
	if f["type"] != "provider" {
		return l.envVerbBody(args)
	}
	if !l.session.routes.providerStart(name) {
		return 1
	}
	committed := false
	holder := ""
	users := bridge.BridgeFiles(filepath.Join(l.env.dir, "auth"), name)[2]
	defer func() {
		if committed {
			return
		}
		if holder != "" {
			util.EndRouteHold(holder, users)
		}
		l.session.routes.providerStop()
	}()
	var held bool
	holder, held = l.session.routes.routeHold(filepath.Join(l.env.dir, "auth"), name)
	if !held {
		if l.session.routes.prepCtx().Err() == nil {
			l.env.err("could not keep a hold on the bridge for '" + name + "'; the route was not started — try again")
		}
		return 1
	}
	env, ok := l.session.profileEnvironment(name, func(string) {})
	if !ok || l.session.routes.prepCtx().Err() != nil {
		return 1
	}
	if len(env) > 0 {
		fmt.Println(strings.Join(env, "\n"))
	}
	p := l.session.routes.providerSnapshot()
	fmt.Println("ANTHROPIC_BASE_URL=http://127.0.0.1:" + p.port)
	fmt.Println("ANTHROPIC_API_KEY=" + p.key)
	fmt.Println("CCMORPH_ROUTE_HANDLE=provider|" + p.pid + "|" + p.td + "|" + p.auth + "|" + holder)
	if l.session.routes.prepCtx().Err() != nil {
		return 1
	}
	committed = true
	return 0
}

// routeStop retires a route _route_env started; only a provider ever opens one.
// The handle names the profile's shared bridge and the holder that owns the
// route's use of it, so retiring it leaves a bridge a session or another route
// still uses running (#300).
func (l *launchController) routeStop(args []string) int {
	if len(args) == 0 || !strings.HasPrefix(args[0], "provider|") {
		return 0
	}
	parts := strings.Split(args[0], "|")
	for len(parts) < 5 {
		parts = append(parts, "")
	}
	if !ordjson.IsDigits(parts[1]) {
		return 1
	}
	flow := l.session.routes
	flow.mu.Lock()
	flow.provider.pid, flow.provider.td, flow.provider.auth, flow.provider.holder = parts[1], parts[2], parts[3], parts[4]
	flow.mu.Unlock()
	flow.providerStop()
	return 0
}

// packageInstructions leaves installation changes to Homebrew or the source checkout.
func (l *launchController) packageInstructions(verb string) int {
	root := filepath.Dir(l.env.libDir)
	if paths.Lexists(filepath.Join(root, ".git")) {
		if verb == "update" {
			l.env.err("Update this source checkout: git -C " + paths.ShellQuote(root) + " pull && make -C " + paths.ShellQuote(root) + " shim")
		} else {
			l.env.err("Remove " + paths.ShellQuote(filepath.Join(root, "bin")) + " from PATH to stop using this source checkout")
		}
	} else if verb == "update" {
		l.env.err("Run: brew upgrade ccmorph")
	} else {
		l.env.err("Run: brew uninstall ccmorph")
	}
	return 1
}

func printStatus(kind, msg string) {
	symbols := map[string][2]string{"OK": {"✓", "d77757"}, "FAIL": {"✗", "ff6b80"},
		"WARN": {"!", "ffc107"}, "INFO": {"ℹ", "b1b9f9"}, "SKIP": {"–", "999999"}}
	s, ok := symbols[kind]
	switch {
	case !ok:
		fmt.Println(kind + " " + msg)
	case isTTY(1) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb":
		var r, g, b int
		fmt.Sscanf(s[1], "%02x%02x%02x", &r, &g, &b)
		fmt.Printf("\033[38;2;%d;%d;%dm%s\033[0m %s\n", r, g, b, s[0], msg)
	case isTTY(1):
		fmt.Println(s[0] + " " + msg)
	default:
		fmt.Println(kind + " " + msg)
	}
}
