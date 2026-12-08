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
	"help": true, "version": true, "run": true, "start": true, "price": true, "router": true, "check": true, retiredVerb: true}

// helpAsked reports whether any word asks for help.
func helpAsked(words []string) bool {
	return slices.Contains(words, "-h") || slices.Contains(words, "--help")
}

// helpTopic reports a word that has a help page of its own: a topic below the
// everyday groups or the full `all` page. The -h/--help forms use it to tell
// a named topic from trailing words that are no topic at all (#1283).
func helpTopic(word string) bool {
	if word == "all" {
		return true
	}
	_, ok := usageTopics[word]
	return ok
}

// verbArity is the most words each public command takes after the verb itself.
// One more is refused before anything runs. run and probe are handled apart:
// run's words after the profile are Claude Code's, and probe's are parsed by
// context-probe, which reports its own usage.
var verbArity = map[string]int{"list": 0, "use": 1, "cred": 1, "inspect": 1, "context": 3,
	"models": 2, "rm": 1, "mv": 2, "get": 2, "set": 3, "config": 1, "add": 1, "login": 1,
	"hop": 1, "quota": 2, "doctor": 2, "update": 1, "uninstall": 0, "version": 0, "help": 1,
	"profile": 0, "check": 3}

// usageLine is the Usage line of a command's help page, shared with its errors
// so the two cannot drift apart.
func usageLine(topic string) string {
	if topic == "get" || topic == "set" {
		if topic == "set" {
			return "ccmorph set [profile] [model|effort] [value]"
		}
		return "ccmorph get [profile] [model|effort|base_url|api_key|--json]"
	}
	return usageTopics[topic][0]
}

// extraArg refuses a word beyond what the command takes, naming it.
func (l *launcher) extraArg(verb, word string) int {
	l.err("unexpected argument '" + word + "'")
	l.err("usage: " + usageLine(verb))
	return 2
}

// unboundedVerbs are the public verbs verbArity does not count: run's words
// after the profile are Claude Code's, probe's are context-probe's, and
// router and price parse their own.
var unboundedVerbs = []string{"price", "probe", "router", "run"}

// retiredVerbs answer only to name the command that replaced them; they stay
// reserved, never a profile name and never forwarded to Claude Code.
var retiredVerbs = []string{"start", "default", "show", "creds", "secret", retiredVerb}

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
		if first == "-h" || first == "--help" {
			// #1283: after ccmorph's own help flags a second word is not a
			// help topic to refuse: `--help --version` answered "unknown help
			// topic '--version'" to a reader who had just asked for help. The
			// global page answers, unless the words are exactly one known
			// topic — `--help update` and `-h uninstall` keep reaching the
			// page they name. The explicit `help <topic>` form below stays
			// strict, so a mistyped topic is still named as one.
			if len(rest) == 1 && helpTopic(rest[0]) {
				return l.usage(rest[0])
			}
			return l.usage("")
		}
		if len(rest) > 1 {
			return l.extraArg("help", rest[1])
		}
		topic := ""
		if len(rest) == 1 {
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
	} else if first == "price" {
		if helpAsked(rest) {
			return l.usage(first)
		}
	} else if first == "probe" || first == retiredVerb {
		// The page is the cli's, as every command's is; answer it before
		// secureDirs, so no picker opens and no state is provisioned.
		if helpAsked(rest) {
			return l.usage("probe")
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
			if len(rest) > 0 && rest[0] == "dispatch" {
				fmt.Print(router.TaskHelp)
				return 0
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
	case "probe", retiredVerb:
		return l.probeVerb(args[1:])
	case "start":
		return l.retired("start", "run", args)
	case "default":
		return l.retired("default", "use", args)
	case "show":
		return l.retired("show", "inspect", args)
	case "creds", "secret":
		return l.retired(first, "cred", args)
	case "_route_env":
		return l.routeEnv(args[1:])
	case "_route_stop":
		return l.routeStop(args[1:])
	case "_env":
		return l.envVerb(args[1:])
	case "list", "use", "cred", "inspect", "context", "models", "_models", "rm", "mv", "get", "set",
		"_menu", "_ui", "config", "add", "login", "hop", "profile", "quota", "price", "router", "check":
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
	base := os.Environ()
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		base = envDrop(base, k) // getenv takes the first copy, so ours must be the only one
	}
	err := syscall.Exec(core, append([]string{core, "launch"}, args...), append(base, env...))
	l.err("cannot start the launch: " + err.Error())
	return 1
}

// probeVerb is `ccmorph probe [profile|-i] [options]`: context-probe with the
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
		return l.badName("probe", args[0])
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
		if !l.judgeProfile(p, "probe") {
			return 1
		}
		if l.noModelList(p) {
			return 1
		}
	}
	// -i chooses the profile only in the leading slot, which the branch above
	// consumed, and the one value a -i may hold is --model's. Anywhere else it
	// chooses nothing — most often because a profile is already named — so
	// ccmorph says that itself, naming both choices, rather than forwarding a
	// word the helper's parser answers for (#1283).
	if freeInteractive(a) >= 0 {
		l.err("usage: " + usageLine("probe"))
		if p, named := profileWord(a); named {
			l.err("-i chooses the profile only before one is named; " + p +
				" is already named. Choose its model: ccmorph probe " + p +
				" --model -i. Choose the profile: ccmorph probe -i")
		} else {
			l.err("-i chooses the profile only as the first word: ccmorph probe -i; " +
				"to choose a model on a named profile: ccmorph probe <profile> --model -i")
		}
		return 2
	}
	// The model to pick is a --model with no value, an empty one or -i, in
	// either spelling; the profile it picks on is --profile or --profile=
	// (#1283: `--profile=k1 --model -i` read as "needs a profile").
	pickAt, pickInline := -1, -1
	for i := len(a) - 1; i >= 0; i-- {
		v := a[i]
		if x, ok := strings.CutPrefix(v, "--model="); ok {
			if x == "" || interactive(x) {
				pickInline = i
			}
			break
		}
		if v == "--model" {
			if i+1 >= len(a) || a[i+1] == "" || interactive(a[i+1]) {
				pickAt = i
			}
			break
		}
	}
	if pickAt >= 0 || pickInline >= 0 {
		p, named := profileWord(a)
		if !named {
			l.err("--model -i needs a profile: ccmorph probe <profile> --model -i")
			return 2
		}
		m, ok := l.pickValue("model", p)
		if !ok {
			return 1
		}
		switch {
		case pickInline >= 0:
			a[pickInline] = "--model=" + m
		case pickAt+1 >= len(a):
			a = append(a, m)
		default:
			a[pickAt+1] = m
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

// profileWord is the profile the assembled probe words name — by --profile
// <name> or --profile=<name> — last spelling first, as the helper reads a
// repeated option.
func profileWord(a []string) (string, bool) {
	for i := len(a) - 1; i >= 0; i-- {
		if v := a[i]; v == "--profile" && i+1 < len(a) {
			return a[i+1], a[i+1] != ""
		} else if p, ok := strings.CutPrefix(v, "--profile="); ok && p != "" {
			return p, true
		}
	}
	return "", false
}

// freeInteractive is the first -i/--interactive in the assembled probe words
// that chooses nothing: the leading selector was consumed before the words
// were built, and the only value a -i may hold is --model's. -1 when every -i
// picks something (#1283).
func freeInteractive(a []string) int {
	for i, v := range a {
		if !interactive(v) {
			continue
		}
		if i > 0 && a[i-1] == "--model" {
			continue
		}
		return i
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
		case a == "-i" || a == "--interactive" || a == "--dangerously-skip-permissions":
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

// helpWidth is the columns a help page wraps to: stdout's terminal width when
// it is a terminal, 0 — no wrapping, the authored lines stay as written — when
// it is a pipe or file, and 80 when a terminal reports no width.
func helpWidth() int {
	if !isTTY(1) {
		return 0
	}
	_, cols := winsize(1)
	if cols < 1 {
		return 80
	}
	return cols
}

// wrapWords breaks text into lines of at most width cells on word boundaries;
// a word is never split, so one wider than width keeps a line of its own.
func wrapWords(text string, width int) []string {
	if width < 1 {
		return []string{text}
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}
	lines, line := []string{}, words[0]
	for _, word := range words[1:] {
		if cells(line)+1+cells(word) <= width {
			line += " " + word
			continue
		}
		lines, line = append(lines, line), word
	}
	return append(lines, line)
}

// wrapBody wraps every line of a help body to width columns, continuing under
// the line's own indent so a wrapped list item stays one item. width 0 returns
// the body unchanged.
func wrapBody(body string, width int) string {
	if width <= 0 {
		return body
	}
	var out []string
	for _, line := range strings.Split(body, "\n") {
		text := strings.TrimLeft(line, " ")
		indent := line[:len(line)-len(text)]
		if cells(line) <= width {
			out = append(out, line)
			continue
		}
		for _, wrapped := range wrapWords(text, width-cells(indent)) {
			out = append(out, indent+wrapped)
		}
	}
	return strings.Join(out, "\n")
}

// helpGrid is grid for the help pages: the same row, but a description longer
// than the width left after the label column wraps under that column, the way
// grid already places a long label's description there. width 0 prints the row
// exactly as grid does.
func helpGrid(w int, label, desc string, width int) {
	if width <= 0 {
		grid(w, label, desc)
		return
	}
	col := 2 + w + 1
	chunks := wrapWords(desc, width-col)
	if len(label) > w {
		fmt.Printf("  %s\n  %-*s %s\n", label, w, "", chunks[0])
	} else {
		fmt.Printf("  %-*s %s\n", w, label, chunks[0])
	}
	for _, chunk := range chunks[1:] {
		fmt.Println(strings.Repeat(" ", col) + chunk)
	}
}

func (l *launcher) usage(topic string) int {
	return l.usageAt(topic, helpWidth())
}

// confDirSpelling is the state root as a help page spells a conf file's
// directory: the root this launcher resolved, cleaned, spelled ~/… under the
// home directory — so the default root spells itself ~/.config/ccmorph and
// only a redirected one changes a page.
func (l *launcher) confDirSpelling() string {
	return paths.SpelledFromHome(l.dir)
}

// profileTemplate is the profile.conf.example this install holds, spelled for a
// help page, or "" when there is none (#392). The code root is lib/'s parent:
// install.sh copies the template to that root on a clone or one-line install;
// a Homebrew package and a source checkout keep the repository's tree, so it
// is in share/ there.
func (l *launcher) profileTemplate() string {
	if l.libDir == "" {
		return ""
	}
	root := filepath.Dir(filepath.Clean(l.libDir))
	for _, p := range []string{
		filepath.Join(root, "profile.conf.example"),
		filepath.Join(root, "share", "profile.conf.example"),
	} {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return paths.SpelledFromHome(p)
		}
	}
	return ""
}

// templateNote ends the config page: where this install keeps the template that
// lists every key a conf file may carry (#392).
func (l *launcher) templateNote() string {
	const lead = "Every key a profile's conf file may carry, including ones no menu offers, is\nlisted with what it does in "
	if p := l.profileTemplate(); p != "" {
		return lead + "this install's template:\n  " + p
	}
	return lead + "the template profile.conf.example, which this\ninstall is missing: reinstall ccmorph to restore it."
}

// usageAt prints a help page wrapped to width columns (helpWidth). width 0 is
// what a pipe receives: the authored lines, unwrapped.
func (l *launcher) usageAt(topic string, width int) int {
	help := func(k, t string) { helpGrid(32, k, t, width) }
	head := func(s string) { fmt.Println("\n" + l.bold + s + l.reset) }
	switch topic {
	case "", "all":
		// `all` is the same page with the rest of the vocabulary below the
		// everyday groups, not the short page printed again inside it (#365).
		all := topic == "all"
		// Every row prints the command's own page synopsis (usageLine), so the
		// list and the pages cannot drift apart again: GH-730 closed that gap
		// for the router row, GH-1034 for the rest of the list, whose hand-
		// copied spellings taught optional profiles as required. run is the one
		// command shown per use instead: each row is one whole invocation whose
		// brackets are true for that use, and the three together name every use
		// a scanner of the list reads.
		fmt.Println("ccmorph — Claude Code profile switcher")
		fmt.Println("\nUsage: ccmorph <command> [arguments]")
		head("Launch:")
		help("ccmorph run", "Launch the default profile")
		help("ccmorph run <profile>", "Use a profile for this session")
		help("ccmorph run -i", "Choose a profile interactively")
		help(usageLine("hop"), "Switch a running session, from inside Claude; without a profile it names the choices")
		head("Profiles:")
		help(usageLine("add"), "Add a profile: sign in with an account or token, or add an API key")
		help(usageLine("list"), "See profiles and the default")
		help(usageLine("quota"), "Plan usage and spend of every profile")
		help(usageLine("use"), "Set the default without launching; no argument shows the current default")
		help(usageLine("config"), "Change model, effort, or connection")
		head("Troubleshooting:")
		help(usageLine("inspect"), "Show effective settings and masking; no secrets")
		help(usageLine("doctor"), "Check why a profile is not working")
		if all {
			head("More commands:")
			help(usageLine("models"), "List models from an API-key endpoint")
			help(usageLine("price"), "Read cached model list prices")
			help(usageLine("check"), "Ask one model one token: does it answer now?")
			help(usageLine("router"), "Spread subagents across profiles; off by default")
			help(usageLine("get"), "Read one profile field, or JSON without the stored key or token")
			help(usageLine("set"), "Save a default; omit value to choose")
			help(usageLine("login"), "Sign in again: a Claude account in its browser, a provider account in its own, or re-allow a refused API key")
			help(usageLine("mv"), "Rename a profile")
			help(usageLine("rm"), "Delete a profile and its private sign-in state")
			help(usageLine("profile"), "Name the profile a session runs on")
			help(usageLine("cred"), "Print a stored secret (sensitive)")
			help(usageLine("update"), "Update to the latest version, or to a branch or tag")
			help(usageLine("uninstall"), "Remove the command; profiles stay")
			head("Advanced troubleshooting (normally automatic):")
			help(usageLine("probe"), "Look up published context window sizes; measuring is opt-in")
			help(usageLine("context"), "Read a model's context limit, set it, or restore automatic discovery")
		}
		// The footer ends whichever page this is, once. Where to start is advice
		// for a reader with no profile yet: one who has any is past it, and the
		// example name might be a profile they already have (#365).
		fmt.Println()
		if len(l.confNames()) == 0 {
			fmt.Println("Start here: ccmorph add work")
		}
		if !all {
			fmt.Println("More commands: ccmorph help all")
		}
		fmt.Println("Command details: ccmorph help <command>")
		fmt.Println("Version: ccmorph --version")
		return 0
	}
	t, ok := usageTopics[topic]
	if !ok {
		l.err("unknown help topic '" + topic + "'. Run: ccmorph help all")
		return 2
	}
	fmt.Println("Usage: " + usageLine(topic))
	fmt.Println()
	body := t[1]
	if topic == "add" {
		// Every machine learns what the More sign-ins row offers and what
		// turns it on, bridge or no bridge; only the discovered provider names
		// stay conditional on one being installed. The prerequisite is the
		// same step the More answer prints, so the page and the menu cannot
		// disagree (#1210 review).
		lines := []string{
			"  More sign-ins: browser and device-code sign-ins use cliproxyapi.",
			"  Install it: " + util.ClipInstallStep() + ", then run: ccmorph add <profile>.",
		}
		if list, _ := addProviders(); len(list) > 0 {
			for _, group := range providerSignInHelpGroups(list) {
				lines = append(lines, "  "+group)
			}
		}
		body = strings.Replace(body, "\n\nCredentials",
			"\n"+strings.Join(lines, "\n")+"\n\nCredentials", 1)
	}
	// A page that names a conf file names the one this launcher reads: the
	// state root follows CCMORPH_STATE_DIR and XDG_CONFIG_HOME, so a redirected
	// root — not the default spelling — is where the advice takes effect.
	// The settings path is copied, not read: it leaves the body here and is
	// printed after the wrap below, so no terminal width can break it across
	// lines or collapse the spaces inside it (GH-730).
	settings := ""
	if l.dir != "" {
		if topic == "router" {
			// The router page names the settings file "router status" names,
			// joined exactly as the router joins it — filepath.Join over the
			// resolved root, the way router.ConfigPath builds its own path —
			// so both screens print the same characters for any spelling of
			// the root, "." among them (GH-730).
			if before, _, found := strings.Cut(body, "\n  ~/.config/ccmorph/router.json"); found {
				body = before
				settings = "  " + filepath.Join(filepath.Clean(l.dir), "router.json")
			}
		} else {
			// Every other page keeps spelling a root under home ~/… (GH-384).
			body = strings.ReplaceAll(body, "~/.config/ccmorph/", l.confDirSpelling()+"/")
		}
	}
	// The template's path is the code's, not the state root's: added after the
	// conf-dir rewrite, so a redirected root never rewrites it (#392).
	if topic == "config" {
		body += "\n\n" + l.templateNote()
	}
	fmt.Println(wrapBody(body, width))
	if settings != "" {
		fmt.Println(settings)
	}
	if pickerTopics[topic] {
		fmt.Println("\n" + wrapBody(pickerNote, width))
	}
	return 0
}

// pickerNote teaches a picker's keys. It ends only the pages whose command can
// open one (#263); a page for a command that never shows a picker stays silent.
const pickerNote = "Pickers: move with the arrow keys, Enter selects, Esc to cancel.\n" +
	"Profile and model lists also let you type to search (with fzf installed);\n" +
	"without fzf, type the number or part of the name of your choice."

// pickerTopics are the help pages whose command, used as its page teaches, can
// open a picker: an omitted argument, -i, or a menu the command always shows.
var pickerTopics = map[string]bool{"run": true, "add": true, "config": true, "use": true,
	"inspect": true, "doctor": true, "models": true, "get": true, "set": true, "login": true,
	"cred": true, "probe": true, "context": true}

var usageTopics = map[string][2]string{
	"run": {"ccmorph run [profile] [-i] [-- <claude arguments...>]", `Omit the profile to use your default. -i asks for a profile if needed,
then a model for routed profiles; a gateway with no model saved is
asked on a plain run too. Explicit --model <id> skips the model picker.
Choices apply to this session only; save a default with
ccmorph set <profile> model <id>.

Examples:
  ccmorph run work
  ccmorph run work --model sonnet
  ccmorph run work -- --continue

Native Claude help: ccmorph run <profile> --help`},
	"add": {"ccmorph add <profile>", `Choose how to sign in. Only the selected method asks for credentials:
  Claude account: browser sign-in to your Claude account.
  Claude token: paste a token for scripts/CI, with no browser sign-in. Make
  one with claude setup-token; a valid one starts with sk-ant-oat01-.
  Quota cannot read plan usage.
  API key: sent to Anthropic or a gateway. Paste the complete key for the
  service you pick — API keys have no universal prefix — with no browser
  sign-in.
  The key is checked before saving only if the endpoint answers with a verdict.
  Otherwise the profile can be saved unchecked, and add says so.
  The provider list opens with Anthropic itself, then known gateways.
  Custom endpoint: an http:// or https:// URL with a host; choose Anthropic
  for api.anthropic.com.

Credentials are hidden while typing. Ctrl-C cancels setup.`},
	"config": {"ccmorph config [profile]", `Choose what to change: model and effort, or connection/sign-in details.
Only settings relevant to that task and profile are shown.
Keep the current defaults or select new values. Changes save when you finish;
there is no extra confirmation. Esc cancels a picker without saving.
Changes affect new sessions.

For a single setting: ccmorph set <profile> model|effort [value]

Masking is a line in the profile's conf file, not a menu item: on an API-key
gateway profile, env.CCMORPH_MASK=1 in ~/.config/ccmorph/<profile>.conf sends
secrets as placeholders; ccmorph inspect shows whether it is on.`},
	"check": {"ccmorph check <profile> <model> [--json]", `Ask one model of a profile whether it answers right now: one real request
with one output token, on the route a session of that profile takes, with
its own credential. Each route is asked at most once.
Exit 0 when it answers, 1 when it refuses, 2 for a usage error.
--json prints {"ok","route","status","ms","note"}; note is the upstream's
own reason, empty when it answers. No secret is ever printed.`},
	"list": {"ccmorph list", "List saved profiles. * marks the default used by ccmorph run; private marks one whose history is deleted when the session ends."},
	"price": {"ccmorph price <model>... [--json]", `Read cached model list prices in US dollars per million tokens.
A missing model in a populated cache is unpriced; --json omits it. The cache is never fetched.
An empty cache is reported explicitly. Run a provider profile with ccmorph run <profile> to refresh it.`},

	"quota": {"ccmorph quota [profile] [--json]", `Every profile in one view, grouped by kind: Claude accounts and tokens,
Codex subscriptions, Google AI plans, Antigravity CLI plans, budget accounts,
and API key or provider profiles. Each
plan window is a bar with the percent used and when it resets; a plan tier
comes from the provider's own account data. Plan usage is read for Claude
account, Codex, Google AI and Antigravity CLI profiles; a pasted Claude token
cannot read it. A
rate-limited or unreachable read shows the last good reading and its age.
Gateways and API keys show today's and this month's billed spend from their
receipts, and the account balance where the provider publishes one (DeepSeek,
Kimi, GLM, OpenRouter, SiliconFlow, StepFun). An API-key gateway's endpoint is
also asked whether its listing answers: a refused key (HTTP 401) says
"sign-in refused" and names ccmorph config; a server error (HTTP 5xx) names the
status and ccmorph doctor; an endpoint that answers nothing says its spend is
from local receipts only and names ccmorph doctor. --json carries the same
verdict as checked and, for the two error answers, gateway_probe_error with
the status, reason and next step. --json prints the same data for tools. No
inference, nothing billed.
Omit the profile to list every profile.`},
	// The router page is an interpreted string, not a raw one: no backtick
	// appears anywhere in this entry, so the path line visibly ends at
	// router.json here exactly as it does on the page (GH-730).
	"router": {router.Usage, "Route subagent work across your profiles. Off by default.\n" +
		"on and off take effect for sessions started afterwards. With the router on,\n" +
		"each session gets a delegate tool and Agent hooks: free profiles first, then\n" +
		"the subscription furthest behind its pace, then paid API keys; inside a\n" +
		"profile, the cheapest model that fits the task's kind and tier.\n" +
		"status lists each profile's class and pace, and a legend under the table\n" +
		"defines both. dispatch \"<task>\" runs a task where the router picks; with\n" +
		"--dry-run it only shows that pick: it runs no worker and reserves no\n" +
		"route. report checks the last day's routes, shows each one's verdict,\n" +
		"and lists the route ids accept takes. accept ID pass|fail records\n" +
		"whether a run's effect held:\n" +
		"a merged PR, a passing test. record it once that is known; a second accept\n" +
		"replaces the first. --by SIGNAL names what vouches for it (merged, tests,\n" +
		"a reviewer's name). Its settings live in:\n" +
		"  ~/.config/ccmorph/router.json"},
	"use": {"ccmorph use [profile|-i]", "Set the default without launching. No argument shows the current default."},
	"inspect": {"ccmorph inspect [profile|-i]", `Show effective settings and their sources, never the stored credential.
Omit the profile to inspect the default; -i opens the profile picker.

Masking replaces secrets with placeholders before they reach the endpoint and
puts the real values back in replies. It is off unless the profile's conf file
(~/.config/ccmorph/<profile>.conf) sets env.CCMORPH_MASK=1, and it covers
API-key gateway routes only: a Claude account or api.anthropic.com profile
keeps its direct connection, where nothing is masked.`},
	"doctor": {"ccmorph doctor [--verbose] [profile|-i]", `Read-only checks of the executable, sign-in and endpoint, ending with whether
the profile is ready. --verbose adds a running adapter's processes and ports.
Omit the profile to check the default. Does not repair or launch a session.`},
	"models": {"ccmorph models [profile] [--filtered|--filtered-json]", `List models from an API-key endpoint. Omit the profile to choose one.
--filtered applies profile exclusions; --filtered-json returns JSON.`},
	"get": {"", `Read the default model or effort level that new sessions use; nothing changes.
Omit the profile or the setting to choose it in a picker.
The value is printed to stdout; name both in scripts.
Effort: ` + strings.Join(profile.Efforts, ", ") + `. Available models come from the profile.
base_url prints the endpoint; api_key prints the key or token (a secret).
--json prints one object with profile, type, base_url, model, effort and
tiers; it never carries the stored key or token.
It may stand before or after the profile, and with the profile omitted it is
chosen the same way as above.
A deliberate reveal of the credential: ccmorph get <profile> api_key, or
ccmorph cred <profile>. Both warn on stderr naming the profile before the
secret goes to stdout, so a command substitution captures only the value.
A stored base_url is printed verbatim and may itself carry credentials:
treat --json as configuration, not as safe to share.
With the profile omitted, a leading model or effort names the setting and
the profile is chosen: with one profile it is the answer, with more its
picker opens. A profile named model or effort stays reachable by naming
both words, the profile first: get model model, or get model base_url
for its other fields.
Scripts read a profile only through get, never from its files.`},
	"set": {"", `Save a default for new sessions: the model or the effort level.
Omit the profile, the setting or the value to choose it in a picker.
The saved value goes to stdout for a script to capture; a terminal shows
one confirming line. Name all three in scripts.
With the profile omitted, a leading model or effort is the setting and the
profile is chosen: one saved profile is selected, more open its picker.
A profile named model or effort stays reachable by naming both words,
the profile first: set model effort high.
Effort: ` + strings.Join(profile.Efforts, ", ") + `. Available models come from the profile.`},
	"login": {"ccmorph login [profile|-i]", `Sign in again: a Claude account profile with its browser login, a
provider-backed profile with its own, or let Claude Code use an API-key
profile's key again after it was refused. To replace an API key or token
instead: ccmorph config <profile>`},
	"mv": {"ccmorph mv <old> <new>", "Rename a profile and its private state. Existing destinations are refused."},
	"rm": {"ccmorph rm <profile>", `Delete this profile, its saved credential and private sign-in state.
Shared conversation history is kept. This cannot be undone.
This is always confirmed first, defaulting to No: a terminal answers
the prompt, a pipe answers it with one line (printf 'y' | ...), and
a stdin holding no answer removes nothing. Leftover private state
from a missing profile is confirmed the same way.`},
	"hop": {"ccmorph hop [profile]", `Inside a running Claude Code session, type one of:
  /ccmorph:hop <profile>
  ! ccmorph hop <profile>
The switch happens at once: hop ends this session and the relay resumes the
conversation on the new profile, keeping its model and effort when that profile
serves them. No exit is needed.
Without a profile it names the other profiles to choose from; hopping to the
profile already running changes nothing.
This command does not work from an unrelated terminal.`},
	"profile": {"ccmorph profile", `Inside a running Claude session, type: ! ccmorph profile
It prints the profile the session runs on. The status line names the same
profile without a command, and a hop changes both.`},
	"cred": {"ccmorph cred [profile]", `Print the stored API key or token to stdout. This reveals a secret.
A warning naming the profile goes to stderr before the value, so a script
that captures stdout holds only the secret.
Only profiles with a stored key or token are offered. Name one in scripts.`},
	"update": {"ccmorph update [ref]", `Download the latest release and run its installer, which updates this install
in place. A branch or tag may be named instead (ccmorph update main), but that
archive contains no ccmorph-core binary, so a plain branch update is refused
before anything changes: ccmorph update with no name installs the latest
release, which ships the binary for your platform.
Profiles, credentials and local.sh are kept, and the installer names what it kept.
A git checkout is refused: update it with git.
A Homebrew install is refused: update it with Homebrew instead:
  brew upgrade ccmorph
Needs the install.sh that sits beside the library; without it, run the one-line
install from the README once.`},
	"uninstall": {"ccmorph uninstall", `Remove the ccmorph command from ~/.local/bin. Your profiles and credentials stay
in ~/.config/ccmorph; it lists what it left (state, usage receipts, keychain
items) with the commands that remove them, if you want them gone.
A Homebrew install is not removed by this command: it lives under Homebrew's
prefix, not in ~/.local/bin. Remove it with Homebrew instead:
  brew uninstall ccmorph
Needs the install.sh that sits beside the library.`},
	"probe": {"ccmorph probe [profile] [options]", `Look up each model's context window size, the most tokens one session can hold,
in what the gateway publishes and in the model catalogue, and save the sizes for
new sessions. Omit the profile to look up every API-key, proxy and provider
profile. A model with no size found still works, at Claude Code's 200,000-token
default. No inference request is made unless --allow-inference.

Options:
  -i                         Choose the profile from a list (as the first word)
  --profile <name>           Look up this profile; repeat for more
  --model <id>               Only this model; repeat for more, or -i to choose
  --check                    Show what would change and save nothing
  --declared-only            Use published sizes only, no inference (default)
  --allow-inference          Measure --model with a large prompt; may be billed
  --probe-all                With --allow-inference, measure a sized model too
  --bisect                   If a refusal names no limit, try shorter prompts
  --bisect-accepts <n>       Stop --bisect after n accepted prompts (default 1)
  --probe-timeout <seconds>  Longest wait for each gateway reply (default 10)
  --deadline <seconds>       Time limit for the whole run (default 30)
  --listing-stdin            Size a model listing read from stdin (used by run)
  --jobs <n>                 Ignored; kept so older scripts still work
  -h, --help                 Show this page

--allow-inference needs one profile and one --model; --probe-all and --bisect
need --allow-inference.`},
	"context": {"ccmorph context <profile> <model> [tokens|auto]", `Read a context limit, set a known token count, or restore automatic discovery.
Normally unnecessary: compatibility and context limits are automatic.`},
	"help": {"ccmorph help [command|all]", `Show the everyday commands, every command (all), or one command's page.
-h or --help after any command shows that command's page.`},
	"version": {"ccmorph version", "Print the installed version of ccmorph. Same as ccmorph --version, -v or -V."},
}
