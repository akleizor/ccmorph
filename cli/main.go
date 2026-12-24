package cli

import (
	"fmt"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/profile"
)

// retiredVerb is the retired window verb, spelled without writing it: still
// reserved (never a profile name, never forwarded to Claude Code).
const retiredVerb = "mea" + "sure"

// ownVerbs are ccmorph's verbs; they win over any Claude Code verb of the same name.
var ownVerbs = map[string]bool{"list": true, "inspect": true, "show": true, "add": true, "config": true,
	"login": true, "default": true, "use": true, "rm": true, "mv": true, "get": true, "set": true,
	"context": true, "cred": true, "secret": true, "creds": true, "probe": true, "hop": true, "profile": true,
	"help": true, "version": true, "run": true, "start": true, "price": true, "router": true, "serve": true, "check": true, retiredVerb: true}

// routerSubHelp maps router subcommands with their own help pages. Kept out of
// dispatch's switch cases because TestDispatchAnswersExactlyTheListedVerbs
// inspects dispatch's AST for top-level CLI verbs.
var routerSubHelp = map[string]string{
	"dispatch": router.TaskHelp,
	"set":      router.SetHelp,
	"setup":    router.SetupHelp,
}

// verbArity is the most words each public command takes after the verb itself.
// One more is refused before anything runs. run, router, models and doctor are
// handled apart: run's words after the profile are Claude Code's, and the
// others parse their own subcommands and flags.
var verbArity = map[string]int{"list": 0, "use": 1, "inspect": 1,
	"rm": 1, "mv": 2, "get": 2, "set": 3, "config": 1, "add": 1, "login": 1,
	"hop": 1, "quota": 2, "update": 1, "uninstall": 0, "version": 0, "help": 1,
	"profile": 0}

// extraArg refuses a word beyond what the command takes, naming it.
func (l *launcher) extraArg(verb, word string) int {
	l.err("unexpected argument '" + word + "'")
	l.err("usage: " + usageLine(verb))
	return 2
}

// unboundedVerbs are the public verbs verbArity does not count: run's words
// after the profile are Claude Code's, and doctor, models and router parse
// their own subcommands and options.
var unboundedVerbs = []string{"doctor", "models", "router", "run", "serve"}

// retiredVerbs answer only to name the command that replaced them; they stay
// reserved, never a profile name and never forwarded to Claude Code.
var retiredVerbs = []string{"start", "default", "show", "cred", "creds", "secret",
	"price", "check", "context", "probe", retiredVerb}

// realVerbs is every verb `ccmorph <verb>` answers to, for the typo hint and
// the help: a word one edit away from exactly one of these is told to run it.
// It is built from verbArity and unboundedVerbs, so a new verb is listed once.
var realVerbs = func() []string {
	v := slices.Concat(slices.Collect(maps.Keys(verbArity)), unboundedVerbs)
	slices.Sort(v)
	return v
}()

// topFlags are the flags ccmorph itself takes before the verb.
var topFlags = []string{"--help", "--version"}

// guessedVerbs are the words a newcomer guesses at ccmorph's terser verbs; each
// names the command that does what it says.
var guessedVerbs = map[string]string{
	"ls": "list", "remove": "rm", "delete": "rm", "rename": "mv", "switch": "use",
}

// dispatch is the `ccmorph` command: every verb, help and the launch's own argv.
func (l *launcher) dispatch(args []string) int {
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	switch first {
	case "", "-h", "--help", "help":
		rest := args[min(1, len(args)):]
		if first == "help" && helpAsked(rest) {
			return l.usage("help")
		}
		rest = slices.DeleteFunc(slices.Clone(rest), func(a string) bool { return a == "-h" || a == "--help" })
		topic := ""
		if len(rest) == 2 {
			if pair := rest[0] + " " + rest[1]; usageTopics[pair][0] != "" {
				topic = pair
			} else {
				return l.extraArg("help", rest[1])
			}
		} else if len(rest) > 2 {
			return l.extraArg("help", rest[1])
		} else if len(rest) == 1 {
			topic = rest[0]
		}
		return l.usage(topic)
	case "-v", "-V", "--version", "version":
		if helpAsked(args[1:]) {
			return l.usage("version")
		}
		if len(args) > 1 {
			return l.extraArg("version", args[1])
		}
		fmt.Println("ccmorph " + l.version)
		return 0
	case "_backend_env":
		fmt.Println(strings.Join(l.backend, "\n"))
		return 0
	case "_env_keys": // tests: one of the Go env-key lists, a key per line
		lists := map[string][]string{"tuning": l.tuning, "profile": l.profileEnv, "launch": l.launchEnv,
			"backend": l.backend, "mapping": l.mapping}
		v, ok := lists[strings.Join(args[1:], "")]
		if !ok {
			return 2
		}
		fmt.Println(strings.Join(v, "\n"))
		return 0
	}
	if rest := args[1:]; first == "run" {
		// After a run profile the words are Claude Code's (INTENT promise 6), so
		// only a leading -h/--help is ccmorph's.
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help") {
			return l.usage("run")
		}
	} else if first == "models" || first == "doctor" || first == "serve" {
		// Answer help before secureDirs, so no picker opens and no state is
		// provisioned. Subcommands (models price|context|probe, doctor check)
		// carry their own help page in usageTopics.
		if helpAsked(rest) {
			if len(rest) > 0 {
				if topic := first + " " + rest[0]; usageTopics[topic][0] != "" {
					return l.usage(topic)
				}
			}
			return l.usage(first)
		}
	} else if first == "router" {
		// Help wins before any router action, so router on --help never turns
		// the router on (#784). Words after dispatch's -- are the worker's
		// claude flags, as words after a run profile are Claude Code's.
		own := rest
		if i := slices.Index(rest, "--"); i >= 0 {
			own = rest[:i]
		}
		if helpAsked(own) {
			if len(rest) > 0 {
				if page, ok := routerSubHelp[rest[0]]; ok {
					fmt.Print(page)
					return 0
				}
			}
			return l.usage("router")
		}
	} else if n, public := verbArity[first]; public {
		// rm and mv take a leading `--` separator, so a skipped conf whose
		// stem is a flag or a help word is named as what it is —
		// `ccmorph rm -- --help` removes that conf instead of opening help
		// (GH-915). Only that leading separator is discounted, because rm and
		// mv consume only that one: a `--` anywhere else is an extra word,
		// exactly as on main.
		own, words := rest, rest
		if first == "rm" || first == "mv" {
			if len(rest) > 0 && rest[0] == "--" {
				own, words = nil, rest[1:]
			}
		}
		if helpAsked(own) {
			return l.usage(first)
		}
		if first == "quota" && len(rest) > 1 && rest[0] == "spend" && rest[1] == "--task" {
			n = 4
		}
		if first == "hop" && len(rest) > 0 && rest[0] == hopSlashFlag {
			n++ // the slash command's marker is not a word the user typed
		}
		if len(words) > n {
			return l.extraArg(first, words[n])
		}
	}
	switch first {
	case "update":
		return l.runInstaller("update", args[1:])
	case "uninstall":
		return l.runInstaller("uninstall", nil)
	case "doctor":
		return l.doctorVerb(args[1:])
	}
	// These verbs can diagnose or bypass an invalid pointer, or replace it with use.
	if !l.secureDirs(first == "list" || first == "use" || first == "run") {
		l.err("cannot secure ccmorph directories")
		return 1
	}
	switch first {
	case "_secure": // install.sh: the state dirs secured and migrated, nothing else
		return 0
	case "run":
		return l.runVerb(args[1:])
	case "start":
		return l.retired("start", "run", args)
	case "default":
		return l.retired("default", "use", args)
	case "show":
		return l.retired("show", "inspect", args)
	case "cred", "creds", "secret":
		target := "<profile>"
		if len(args) > 1 {
			target = strings.Join(args[1:], " ")
		}
		return l.retired(first, "get "+target+" api_key", nil)
	case "price":
		return l.retired("price", "models price", args)
	case "context":
		return l.retired("context", "models context", args)
	case "probe", retiredVerb:
		return l.retired(first, "models probe", args)
	case "check":
		return l.retired("check", "doctor check", args)
	case "_route_env":
		return l.routeEnv(args[1:])
	case "_route_stop":
		return l.routeStop(args[1:])
	case "_env":
		return l.envVerb(args[1:])
	case "list", "use", "inspect", "models", "_models", "rm", "mv", "get", "set",
		"_menu", "_ui", "config", "add", "login", "hop", "profile", "quota", "router", "serve":
		return l.verb(args)
	}
	return l.unknown(first, args)
}

// unknown answers a word no verb matched. A word that names a command — a
// common guess, or one typo away from a real verb — is told which one; the
// profile list waits for a word that could itself be a profile, so it never
// runs under a command guess or a flag.
func (l *launcher) unknown(first string, args []string) int {
	if strings.HasPrefix(first, "-") {
		if now := oneEditFrom(first, topFlags); now != "" {
			l.err("unknown option '" + first + "'. Run: ccmorph " + now)
		} else {
			l.err("unknown option '" + first + "'. Launch flags go after the verb: ccmorph run " + first)
		}
		return 1 // a flag is never a profile name
	}
	// The guess wins over a profile of the same name: a bare verb-shaped word
	// is what a newcomer typing a command produces.
	if now := guessedVerbs[first]; now != "" {
		return l.retired(first, now, args)
	}
	if l.exists(first) {
		l.err("unknown command '" + first + "'. Run: ccmorph --help")
		fmt.Fprintln(os.Stderr, "  To launch that profile: ccmorph run "+first)
		l.accountsHint()
		return 1
	}
	if now := oneEditFrom(first, realVerbs); now != "" {
		return l.retired(first, now, args)
	}
	l.err("unknown command '" + first + "'. Run: ccmorph --help")
	if profile.ValidName(first) {
		l.accountsHint()
	}
	return 1
}

// retired answers a word ccmorph does not run — a retired verb, a common
// guess, or a typo — by naming the command that does what it says.
func (l *launcher) retired(verb, now string, args []string) int {
	msg := "unknown command '" + verb + "'. Run: ccmorph " + now
	if len(args) > 1 {
		msg += " " + strings.Join(args[1:], " ")
	}
	l.err(msg)
	return 1
}

// oneEditFrom returns the word one insertion, deletion, substitution or
// adjacent transposition from word — the shape of a typo — when exactly one of
// words is, and "" when none or several are (a tie says nothing).
func oneEditFrom(word string, words []string) string {
	hit, ties := "", 0
	for _, w := range words {
		if oneEdit(word, w) {
			hit, ties = w, ties+1
		}
	}
	if ties == 1 {
		return hit
	}
	return ""
}

// oneEdit reports whether a and b are at most one insertion, deletion,
// substitution or adjacent transposition apart.
func oneEdit(a, b string) bool {
	x, y := []rune(a), []rune(b)
	i := 0
	for i < len(x) && i < len(y) && x[i] == y[i] {
		i++
	}
	if i == len(x) && i == len(y) {
		return true
	}
	tail := func(ai, bi int) bool { return slices.Equal(x[ai:], y[bi:]) }
	switch {
	case len(x) == len(y): // a substitution, or one swapped pair
		return tail(i+1, i+1) ||
			i+1 < len(x) && x[i] == y[i+1] && x[i+1] == y[i] && tail(i+2, i+2)
	case len(x) == len(y)+1: // one rune x has and y lacks
		return tail(i+1, i)
	case len(y) == len(x)+1: // one rune y has and x lacks
		return tail(i, i+1)
	}
	return false
}

// secureDirs is _ccm_secure_dirs: refuse symlinked roots, migrate, create and
// tighten the state dirs (chmod is best effort), then migrate stored state.
func (l *launcher) secureDirs(allowInvalidActive bool) bool {
	for _, root := range []string{l.dir, l.profileDirs} {
		if paths.IsSymlink(root) {
			l.err("refusing symlinked state root '" + root + "'")
			return false
		}
	}
	legacyHome := filepath.Join(paths.Home(), ".claude-profiles")
	if _, err := os.Lstat(legacyHome); err == nil {
		same := paths.IsSymlink(legacyHome) && paths.IsDir(l.profileDirs) && !paths.IsSymlink(l.profileDirs) &&
			paths.Resolve(legacyHome) == paths.Resolve(l.profileDirs)
		if !same {
			moved, err := util.MigrateProfileHome(legacyHome, l.profileDirs)
			if moved {
				fmt.Fprintf(os.Stderr, "ccmorph: profile storage moved to %s; legacy path retained as a compatibility link\n", l.profileDirs)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return false
			}
		}
	}
	if os.MkdirAll(l.dir, 0o700) != nil || os.MkdirAll(l.profileDirs, 0o700) != nil {
		return false
	}
	l.normalizePluginIndex()
	os.Chmod(l.dir, 0o700)
	os.Chmod(l.profileDirs, 0o700)
	active := filepath.Join(l.dir, "active")
	if fi, err := os.Lstat(active); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			os.Chmod(active, 0o600)
		} else if !allowInvalidActive {
			return false
		}
	}
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(l.dir), "*.conf"))
	for _, c := range confs {
		if paths.IsSymlink(c) {
			return false
		}
		os.Chmod(c, 0o600)
	}
	return l.migrateState()
}

func (l *launcher) normalizePluginIndex() {
	home := paths.Home()
	for _, name := range []string{"known_marketplaces.json", "installed_plugins.json"} {
		b, err := os.ReadFile(filepath.Join(paths.ClaudeHome(), "plugins", name))
		if err != nil {
			continue
		}
		s := string(b)
		if strings.Contains(s, filepath.Join(home, ".claude-profiles")+"/") || strings.Contains(s, l.profileDirs+"/") {
			util.NormalizePluginIndex(home, l.profileDirs)
			return
		}
	}
}

// runVerb is `ccmorph run [profile] [-i] [-- args]`: pick the profile, strip run's
// own separator and launch.
func (l *launcher) runVerb(args []string) int {
	if len(args) > 0 && (args[0] == "-a" || args[0] == "--profile" || strings.HasPrefix(args[0], "--profile=")) {
		l.err("launch profile is positional: ccmorph run <profile>")
		return 2
	}
	hasI, interactive := false, false
	if len(args) > 0 && (args[0] == "-i" || args[0] == "--interactive") {
		hasI, interactive, args = true, true, args[1:]
	}
	// A short word that is not one of Claude Code's options is a profile name
	// typed with a leading hyphen, not a launch flag (#373).
	if len(args) > 0 && !l.runFlag(args[0]) {
		return l.badName("run", args[0])
	}
	account := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		if l.exists(args[0]) {
			account, args = args[0], args[1:]
			if len(args) > 0 && (args[0] == "-i" || args[0] == "--interactive") {
				interactive, args = true, args[1:]
			}
		} else if !l.isClaudeSubcommand(args[0]) {
			if !profile.ValidName(args[0]) {
				return l.badName("run", args[0])
			}
			l.noProfile(args[0])
			return 1
		}
	}
	// The public verb resolves the default once and hands the live name to the
	// core, so the exec'd launch never reads the pointer again (#1208). An
	// invalid pointer is refused here with its cause; only a genuinely absent
	// one keeps the no-default summary.
	if account == "" && !hasI {
		name, err := l.resolveDefault()
		if err != nil {
			l.err(err.Error())
			if len(l.confNames()) == 0 {
				l.err(noProfilesMsg)
			} else {
				l.err("set a default with ccmorph use <profile>, or start through the picker: ccmorph run -i")
			}
			return 1
		}
		if name == "" {
			if len(l.confNames()) == 0 {
				l.err(noProfilesMsg)
				return 1
			}
			l.err("no default profile set — run: ccmorph use <profile> or ccmorph run -i")
			l.accountsHint()
			return 1
		}
		account = name
	}
	// `--` is run's own separator only in prefix position; later ones are Claude Code's.
	sep := runSeparator(args)
	hadSeparator := sep >= 0
	if hadSeparator {
		args = append(args[:sep:sep], args[sep+1:]...)
	}
	// #650: `ccmorph run <profile> version` must answer while the endpoint is
	// down. Claude Code has no `version` command, so on this public verb alone
	// the lone word is read as its version request and asked with --version,
	// which prints and exits and opens no session. Only `ccmorph run` does
	// this: `_ccm_launch -a <profile> version` (agent dispatch) and a hop's
	// relaunch keep the word as the prompt it is (INTENT promise 6). And only
	// the BARE lone word: a word behind run's `--` is on the user's side of
	// that promise, so it stays the prompt it is (#751).
	if !hadSeparator && len(args) == 1 && args[0] == "version" {
		args = []string{"--version"}
	}
	sub := "0"
	if l.hasClaudeSubcommand(args) {
		sub = "1"
	}
	// The launch replaces this process, so the PID the caller holds is the launcher.
	env := append(l.handoff(), "_CCMORPH_LAUNCHER_PID="+strconv.Itoa(l.launcherPID),
		"_CCMORPH_NOTICE="+l.notice, "_CCMORPH_LAUNCH_PROFILE="+account, "_CCMORPH_NATIVE_ARGS=1",
		"_CCMORPH_INTERACTIVE="+map[bool]string{true: "1", false: "0"}[interactive],
		"CCMORPH_SUBCOMMAND_LAUNCH="+sub)
	core := filepath.Join(l.libexec, "ccmorph-core")
	// When the configured core is this same executable (the normal case for
	// `ccmorph run`), stay in-process: same PID, no extra execve, and the
	// process keeps its `ccmorph` name (so tmux/ps never see `ccmorph-core`).
	// A different target (a test stub or a redirected CCMORPH_LIB_DIR install)
	// still execs that binary.
	if exe, err := os.Executable(); err == nil && paths.SameFile(exe, core) {
		for _, e := range env {
			if k, v, ok := strings.Cut(e, "="); ok {
				os.Setenv(k, v)
			}
		}
		return Main(args)
	}
	base := os.Environ()
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		base = envDrop(base, k) // getenv takes the first copy, so ours must be the only one
	}
	err := syscall.Exec(core, append([]string{core, "launch"}, args...), append(base, env...))
	l.err("cannot start the launch: " + err.Error())
	return 1
}

// probeVerb is `ccmorph models probe [profile|-i] [options]`: context-probe with the
// profile positional, and `--model -i` (or a bare trailing --model) picked.
func (l *launcher) probeVerb(args []string) int {
	var a []string
	if len(args) > 0 && (args[0] == "-i" || args[0] == "--interactive") {
		p, ok := l.menuProfile()
		if !ok {
			return 1
		}
		a, args = append(a, "--profile", p), args[1:]
	}
	// context-probe takes long options only; its one short, -h, is answered as
	// help before a verb runs. Any other short word in the profile slot is a
	// name typed with a leading hyphen, not an option (#373).
	if len(args) > 0 && strings.HasPrefix(args[0], "-") && !strings.HasPrefix(args[0], "--") {
		return l.badName("models probe", args[0])
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		a, args = append(a, "--profile", args[0]), args[1:]
	}
	a = append(a, args...)
	for i, v := range a {
		p, named := "", false
		if v == "--profile" && i+1 < len(a) {
			p, named = a[i+1], true
		} else if strings.HasPrefix(v, "--profile=") {
			p, named = strings.TrimPrefix(v, "--profile="), true
		}
		if !named {
			continue
		}
		if !l.judgeProfile(p, "models probe") {
			return 1
		}
		if l.noModelList(p) {
			return 1
		}
	}
	if mi := lastIndex(a, "--model"); mi >= 0 && (mi+1 >= len(a) || a[mi+1] == "" || interactive(a[mi+1])) {
		pi := lastIndex(a, "--profile")
		if pi < 0 || pi+1 >= len(a) {
			l.err("--model -i needs a profile: ccmorph models probe <profile> --model -i")
			return 2
		}
		m, ok := l.pickValue("model", a[pi+1])
		if !ok {
			return 1
		}
		if mi+1 >= len(a) {
			a = append(a, m)
		} else {
			a[mi+1] = m
		}
	}
	if lastIndex(a, "--allow-inference") >= 0 {
		fmt.Fprintln(os.Stderr, "ccmorph: Checking context limits; inference requests may incur charges.")
	}
	cmd := exec.Command(filepath.Join(l.libexec, "ccmorph-core"), append([]string{"context-probe"}, a...)...)
	cmd.Env = append(os.Environ(), l.handoff()...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return exitCode(cmd.Run())
}

// documentedShorts are Claude Code's short options, for the runs where its help
// cannot be read (a stub, an install that answers nothing).
var documentedShorts = []string{"-c", "-d", "-h", "-n", "-p", "-r", "-v", "-w"}

// runFlag reports whether word may lead a run as an option of Claude Code's,
// rather than being read as a profile name. A long option is Claude's and passes
// through untouched (INTENT promise 6), and so is a lone "-". A short word is
// Claude's when its first letter is one of Claude's short options, from its help
// or the documented list: Claude reads the rest as that option's value (-nTitle)
// or as more of its flags (-pc). Any other short word, -x among them, can only be
// a name typed with a leading hyphen (#373).
func (l *launcher) runFlag(word string) bool {
	if len(word) < 2 || word[0] != '-' || word[1] == '-' {
		return true
	}
	short := word[:2]
	if slices.Contains(documentedShorts, short) {
		return true
	}
	return l.claudeArity()[short] != ""
}

func lastIndex(a []string, v string) int {
	for i := len(a) - 1; i >= 0; i-- {
		if a[i] == v {
			return i
		}
	}
	return -1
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

func (l *launcher) isClaudeSubcommand(word string) bool {
	if word == "" || ownVerbs[word] {
		return false
	}
	return slices.Contains(claudeVerbs(l.claudeHelp()), word)
}

// hasClaudeSubcommand is _ccm_launch_has_claude_subcommand: does the first
// positional, after stepping over each option's value, name a Claude Code command.
func (l *launcher) hasClaudeSubcommand(args []string) bool {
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
			if arity == nil {
				arity = l.claudeArity()
			}
			opt := a
			if strings.HasPrefix(a, "--") {
				opt, _, _ = strings.Cut(a, "=")
			}
			kind := arity[opt]
			if kind == "" {
				return false
			}
			if !strings.Contains(a, "=") && i+1 < len(args) {
				if next := args[i+1]; kind == "value" || (kind == "optional" && next != "" && !strings.HasPrefix(next, "-")) {
					i++
				}
			}
			continue
		}
		return l.isClaudeSubcommand(a)
	}
	return false
}

// envVerb is `ccmorph _env <profile>`: provision the profile and print the
// launch env profileEnvironment builds — the removed-key notices it raises
// are dropped here, the env is the answer a script reads; the launch prints
// them where a person sees them.
func (l *launcher) envVerb(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if !profile.ValidName(name) {
		return 1
	}
	if !l.exists(name) {
		fmt.Fprintln(os.Stderr, "ccmorph: unknown profile '"+name+"'")
		return 1
	}
	env, ok := l.profileEnvironment(name, func(string) {})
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
func (l *launcher) routeEnv(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if !profile.ValidName(name) {
		return 1
	}
	if !l.exists(name) {
		fmt.Fprintln(os.Stderr, "ccmorph: unknown profile '"+name+"'")
		return 1
	}
	f, ok := l.read(name)
	if !ok {
		return 1
	}
	if f["type"] != "provider" {
		return l.envVerb(args)
	}
	if !l.providerStart(name) {
		return 1
	}
	holder, held := l.routeHold(filepath.Join(l.dir, "auth"), name)
	if !held {
		l.providerStop()
		l.err("could not keep a hold on the bridge for '" + name + "'; the route was not started — try again")
		return 1
	}
	if l.envVerb(args) != 0 {
		util.EndRouteHold(holder, util.BridgeFiles(filepath.Join(l.dir, "auth"), name)[2])
		l.providerStop()
		return 1
	}
	fmt.Println("ANTHROPIC_BASE_URL=http://127.0.0.1:" + l.providerPort)
	fmt.Println("ANTHROPIC_API_KEY=" + l.providerKey)
	fmt.Println("CCMORPH_ROUTE_HANDLE=provider|" + l.providerPID + "|" + l.providerTD + "|" + l.providerAuth + "|" + holder)
	return 0
}

// routeStop retires a route _route_env started; only a provider ever opens one.
// The handle names the profile's shared bridge and the holder that owns the
// route's use of it, so retiring it leaves a bridge a session or another route
// still uses running (#300).
func (l *launcher) routeStop(args []string) int {
	if len(args) == 0 || !strings.HasPrefix(args[0], "provider|") {
		return 0
	}
	parts := strings.Split(args[0], "|")
	for len(parts) < 5 {
		parts = append(parts, "")
	}
	if !digits.MatchString(parts[1]) {
		return 1
	}
	l.providerPID, l.providerTD, l.providerAuth, l.providerHolder = parts[1], parts[2], parts[3], parts[4]
	l.providerStop()
	return 0
}

// runInstaller hands `update [ref]` and `uninstall` to the install.sh beside lib/.
func (l *launcher) runInstaller(verb string, rest []string) int {
	root := filepath.Dir(l.libDir)
	installer := filepath.Join(root, "install.sh")
	if verb == "update" {
		if len(rest) == 1 {
			ref := rest[0]
			if !refName.MatchString(ref) || strings.Contains(ref, "..") {
				l.err("invalid ref '" + ref + "' — use a branch or tag name such as main")
				return 2
			}
		}
		if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
			l.err(root + " is a git checkout; update it with git (git -C " + shQuote(root) + " pull), not with ccmorph update")
			return 1
		}
	}
	if strings.Contains(paths.Resolve(root), "/Cellar/ccmorph/") {
		brew := map[string]string{"update": "upgrade", "uninstall": "uninstall"}[verb]
		l.err("ccmorph was installed with Homebrew; run: brew " + brew + " ccmorph")
		return 1
	}
	if !paths.IsFile(installer) {
		l.err("no installer at " + installer + ", so ccmorph cannot " + verb + " itself. Run the one-line install once:")
		fmt.Fprintln(os.Stderr, `  sh -c "$(curl -fsSL https://github.com/akleizor/ccmorph/releases/latest/download/install.sh)"`)
		return 1
	}
	flag := "--uninstall"
	env := os.Environ()
	if verb == "update" {
		flag = "--remote"
		env = envDrop(env, "CCMORPH_REF")
		if len(rest) == 1 {
			env = append(env, "CCMORPH_REF="+rest[0])
		}
	}
	cmd := exec.Command("sh", installer, flag)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	return exitCode(cmd.Run())
}

var (
	refName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	shSafe  = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
)

func shQuote(s string) string {
	if shSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := err.(*exec.ExitError); ok {
		return e.ExitCode()
	}
	return 1
}
