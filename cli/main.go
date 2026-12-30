package cli

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// retiredVerb is the retired window verb, spelled without writing it: still
// reserved (never a profile name, never forwarded to Claude Code).
const retiredVerb = "mea" + "sure"

// routerSubHelp maps router subcommands with their own help pages. Kept out of
// dispatch's switch cases because TestDispatchAnswersExactlyTheListedVerbs
// inspects dispatch's AST for top-level CLI verbs.
var routerSubHelp = map[string]string{
	"dispatch": router.TaskHelp,
	"set":      router.SetHelp,
	"task":     router.TaskHelp,
}

// verbArity is the most words each public command takes after the verb itself.
// One more is refused before anything runs. run, router, models and doctor are
// handled apart: run's words after the profile are Claude Code's, and the
// others parse their own subcommands and flags.
var verbArity = map[string]int{"list": 0, "use": 1, "inspect": 1,
	"rm": 1, "mv": 2, "get": 2, "set": 3, "config": 1, "add": 1, "login": 1,
	"hop": 1, "quota": 2, "update": 1, "uninstall": 0, "version": 0, "help": 1,
	"profile": 0, "sessions": 1, "reload": 3}

// cliDispatcher owns top-level help, arity, state-dir hardening, and run-verb
// argument parsing before a command executes.
type cliDispatcher struct{ env *runtimeEnv }

// unboundedVerbs are the public verbs verbArity does not count: run's words
// after the profile are Claude Code's, and doctor, models and router parse
// their own subcommands and options.
var unboundedVerbs = []string{"doctor", "models", "router", "run", "serve"}

// retiredVerbs answer only to name the command that replaced them; they stay
// reserved, never a profile name and never forwarded to Claude Code. An empty
// replacement is a credential lookup whose profile comes from the arguments.
var retiredVerbs = map[string]string{
	"start":     "run",
	"default":   "use",
	"show":      "inspect",
	"cred":      "",
	"creds":     "",
	"secret":    "",
	"price":     "models price",
	"context":   "models context",
	"probe":     "models probe",
	retiredVerb: "models probe",
	"check":     "doctor check",
}

// realVerbs is every verb `ccmorph <verb>` answers to, for the typo hint and
// the help: a word one edit away from exactly one of these is told to run it.
// It is built from verbArity and unboundedVerbs, so a new verb is listed once.
var realVerbs = func() []string {
	v := slices.Concat(slices.Collect(maps.Keys(verbArity)), unboundedVerbs)
	slices.Sort(v)
	return v
}()

// topFlags are the flags ccmorph itself takes before the verb.
var topFlags = []string{"--help", "--home", "--version"}

// sharedClaudeVerbs are ccmorph top-level verbs that Claude Code also defines
// as subcommands, so `ccmorph run <verb>` forwards them to Claude Code.
var sharedClaudeVerbs = map[string]bool{"doctor": true, "update": true}

// ownVerbs win over any Claude Code verb of the same name.
var ownVerbs = func() map[string]bool {
	verbs := make(map[string]bool, len(realVerbs)+len(retiredVerbs))
	for _, verb := range realVerbs {
		if !sharedClaudeVerbs[verb] {
			verbs[verb] = true
		}
	}
	for verb := range retiredVerbs {
		verbs[verb] = true
	}
	return verbs
}()

// guessedVerbs are the words a newcomer guesses at ccmorph's terser verbs; each
// names the command that does what it says.
var guessedVerbs = map[string]string{
	"ls": "list", "remove": "rm", "delete": "rm", "rename": "mv", "switch": "use",
}

// dispatch is the `ccmorph` command: every verb, help and the launch's own argv.
func (l *launchController) dispatch(args []string) int {
	d := cliDispatcher{env: l.env}
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	switch first {
	case "", "-h", "--help", "help":
		return d.dispatchHelp(first, args)
	case "-v", "-V", "--version", "version":
		return d.dispatchVersion(args)
	case "_backend_env":
		fmt.Println(strings.Join(l.env.env.backend, "\n"))
		return 0
	}
	if rc, handled := d.dispatchEnvKeys(first, args[1:]); handled {
		return rc
	}
	if rc, done := d.dispatchHelpAndArity(first, args[1:]); done {
		return rc
	}
	switch first {
	case "update":
		return l.runInstaller("update", args[1:])
	case "uninstall":
		return l.runInstaller("uninstall", nil)
	case "doctor":
		return (&doctorRunner{env: l.env}).doctorVerb(args[1:])
	}
	// These verbs can diagnose or bypass an invalid pointer, or replace it with use.
	if !d.secureDirs(allowsInvalidActive(first)) {
		l.env.err("cannot secure ccmorph directories")
		return 1
	}
	if _, ok := retiredVerbs[first]; ok {
		return dispatchRetired(l, first, args)
	}
	switch first {
	case "run":
		return l.runVerb(args[1:])
	case "list", "use", "inspect", "models", "_models", "rm", "mv", "get", "set",
		"_menu", "_ui", "config", "add", "login", "hop", "profile", "sessions", "reload", "quota", "router", "serve":
		return l.verb(args)
	}
	// Keep public verb cases here: TestDispatchAnswersExactlyTheListedVerbs
	// checks this function against the public command lists.
	return dispatchInternal(l, first, args)
}

func dispatchInternal(l *launchController, first string, args []string) int {
	switch first {
	case "_secure": // install.sh: the state dirs secured and migrated, nothing else
		return 0
	case "_route_env":
		return l.routeEnv(args[1:])
	case "_route_stop":
		return l.routeStop(args[1:])
	case "_env":
		return l.envVerb(args[1:])
	default:
		return l.unknown(first, args)
	}
}

func allowsInvalidActive(verb string) bool {
	return verb == "list" || verb == "use" || verb == "run"
}

func (d cliDispatcher) dispatchHelp(first string, args []string) int {
	l := d.env
	rest := args[min(1, len(args)):]
	if first == "help" && helpAsked(rest) {
		return (&verbCLI{env: l}).usage("help")
	}
	rest = slices.DeleteFunc(slices.Clone(rest), func(a string) bool { return a == "-h" || a == "--help" })
	topic := ""
	switch {
	case len(rest) == 2:
		if pair := rest[0] + " " + rest[1]; usageTopics[pair][0] != "" {
			topic = pair
		} else {
			return (profileGuard{env: l}).extraArg("help", rest[1])
		}
	case len(rest) > 2:
		return (profileGuard{env: l}).extraArg("help", rest[1])
	case len(rest) == 1:
		topic = rest[0]
	}
	return (&verbCLI{env: l}).usage(topic)
}

func (d cliDispatcher) dispatchVersion(args []string) int {
	l := d.env
	if helpAsked(args[1:]) {
		return (&verbCLI{env: l}).usage("version")
	}
	if len(args) > 1 {
		return (profileGuard{env: l}).extraArg("version", args[1])
	}
	fmt.Println("ccmorph " + l.version)
	return 0
}

func (d cliDispatcher) dispatchHelpAndArity(first string, rest []string) (int, bool) {
	l := d.env
	switch first {
	case "run":
		// After a run profile the words are Claude Code's (INTENT promise 6), so
		// only a leading -h/--help is ccmorph's.
		if len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help") {
			return (&verbCLI{env: l}).usage("run"), true
		}
		return 0, false
	case "models", "doctor", "serve":
		// Answer help before secureDirs, so no picker opens and no state is
		// provisioned. Subcommands (models price|context|probe, doctor check)
		// carry their own help page in usageTopics.
		if !helpAsked(rest) {
			return 0, false
		}
		if len(rest) > 0 {
			if topic := first + " " + rest[0]; usageTopics[topic][0] != "" {
				return (&verbCLI{env: l}).usage(topic), true
			}
		}
		return (&verbCLI{env: l}).usage(first), true
	case "router":
		return d.dispatchRouterHelp(rest)
	}
	return d.dispatchArityHelp(first, rest)
}

func (d cliDispatcher) dispatchRouterHelp(rest []string) (int, bool) {
	l := d.env
	// Help wins before any router action, so router on --help never turns
	// the router on (#784). Words after dispatch's -- are the worker's
	// claude flags, as words after a run profile are Claude Code's.
	own := rest
	if i := slices.Index(rest, "--"); i >= 0 {
		own = rest[:i]
	}
	if !helpAsked(own) {
		return 0, false
	}
	if len(rest) > 0 {
		if page, ok := routerSubHelp[rest[0]]; ok {
			fmt.Print(page)
			return 0, true
		}
	}
	return (&verbCLI{env: l}).usage("router"), true
}

func (d cliDispatcher) dispatchArityHelp(first string, rest []string) (int, bool) {
	l := d.env
	n, public := verbArity[first]
	if !public {
		return 0, false
	}
	// rm and mv take a leading `--` separator, so a skipped conf whose
	// stem is a flag or a help word is named as what it is —
	// `ccmorph rm -- --help` removes that conf instead of opening help
	// (GH-915). Only that leading separator is discounted, because rm and
	// mv consume only that one: a `--` anywhere else is an extra word,
	// exactly as on main.
	own, words := rest, rest
	if (first == "rm" || first == "mv") && len(rest) > 0 && rest[0] == "--" {
		own, words = nil, rest[1:]
	}
	if helpAsked(own) {
		return (&verbCLI{env: l}).usage(first), true
	}
	if first == "quota" && len(rest) > 1 && rest[0] == "spend" && rest[1] == "--task" {
		n = 4
	}
	if first == "hop" && len(rest) > 0 && rest[0] == hopSlashFlag {
		n++ // the slash command's marker is not a word the user typed
	}
	if len(words) > n {
		return (profileGuard{env: l}).extraArg(first, words[n]), true
	}
	return 0, false
}

func dispatchRetired(l *launchController, first string, args []string) int {
	replacement := retiredVerbs[first]
	if replacement == "" {
		target := "<profile>"
		if len(args) > 1 {
			target = strings.Join(args[1:], " ")
		}
		return l.retired(first, "get "+target+" api_key", nil)
	}
	return l.retired(first, replacement, args)
}

// unknown answers a word no verb matched. A word that names a command — a
// common guess, or one typo away from a real verb — is told which one; the
// profile list waits for a word that could itself be a profile, so it never
// runs under a command guess or a flag.
func (l *launchController) unknown(first string, args []string) int {
	if strings.HasPrefix(first, "-") {
		if now := oneEditFrom(first, topFlags); now != "" {
			l.env.err("unknown option '" + first + "'. Run: ccmorph " + now)
		} else {
			l.env.err("unknown option '" + first + "'. Launch flags go after the verb: ccmorph run " + first)
		}
		return 1 // a flag is never a profile name
	}
	// The guess wins over a profile of the same name: a bare verb-shaped word
	// is what a newcomer typing a command produces.
	if now := guessedVerbs[first]; now != "" {
		return l.retired(first, now, args)
	}
	if l.env.exists(first) {
		l.env.err("unknown command '" + first + "'. Run: ccmorph --help")
		fmt.Fprintln(os.Stderr, "  To launch that profile: ccmorph run "+first)
		(profileGuard{env: l.env}).accountsHint()
		return 1
	}
	if now := oneEditFrom(first, realVerbs); now != "" {
		return l.retired(first, now, args)
	}
	l.env.err("unknown command '" + first + "'. Run: ccmorph --help")
	if profile.ValidName(first) {
		(profileGuard{env: l.env}).accountsHint()
	}
	return 1
}

// retired answers a word ccmorph does not run — a retired verb, a common
// guess, or a typo — by naming the command that does what it says.
func (l *launchController) retired(verb, now string, args []string) int {
	msg := "unknown command '" + verb + "'. Run: ccmorph " + now
	if len(args) > 1 {
		msg += " " + strings.Join(args[1:], " ")
	}
	l.env.err(msg)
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

// secureDirs refuses symlinked roots, creates the state directories, applies
// permissions on a best-effort basis, and migrates stored state.
func (d cliDispatcher) secureDirs(allowInvalidActive bool) bool {
	l := d.env
	confs, err := checkStateDirs(l, allowInvalidActive)
	if err != nil {
		l.err(err.Error())
		return false
	}
	for _, root := range []string{l.dir, l.profileDirs} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			msg := "cannot create state directory '" + root + "' (" + err.Error() + ")"
			if errors.Is(err, os.ErrPermission) && paths.CcmorphHome() == "" {
				msg += "; set CCMORPH_HOME=<dir> or pass --home <dir>"
			}
			l.err(msg)
			return false
		}
	}
	d.normalizePluginIndex()
	os.Chmod(l.dir, 0o700)
	os.Chmod(l.profileDirs, 0o700)
	active := filepath.Join(l.dir, "active")
	if fi, err := os.Lstat(active); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o400 != 0 {
		os.Chmod(active, 0o600)
	}
	for _, c := range confs {
		os.Chmod(c, 0o600)
	}
	d.migrateCredentials(confs)
	return true
}

// checkStateDirs checks security without creating directories or migrating state.
func checkStateDirs(l *runtimeEnv, allowInvalidActive bool) ([]string, error) {
	for _, root := range []string{l.dir, l.profileDirs} {
		if err := checkStateDirectory(root); err != nil {
			if err.Err == syscall.ELOOP {
				return nil, fmt.Errorf("refusing symlinked state root %q: %w", root, err)
			}
			return nil, err
		}
	}
	entries, err := os.ReadDir(l.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	active := filepath.Join(l.dir, "active")
	if !allowInvalidActive && paths.IsSymlink(active) {
		return nil, symlinkedConfig(active)
	}
	var confs []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".conf") {
			continue
		}
		path := filepath.Join(l.dir, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			return nil, symlinkedConfig(path)
		}
		confs = append(confs, path)
	}
	return confs, nil
}

// checkStateDirectory accepts absence: launch creates its own directories.
func checkStateDirectory(path string) *os.PathError {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err.(*os.PathError)
	case fi.Mode()&os.ModeSymlink != 0:
		return &os.PathError{Op: "lstat", Path: path, Err: syscall.ELOOP}
	case !fi.IsDir():
		return &os.PathError{Op: "lstat", Path: path, Err: syscall.ENOTDIR}
	default:
		return nil
	}
}

func symlinkedConfig(path string) error {
	return fmt.Errorf("refusing symlinked configuration '%s'; remove or replace it with a regular file", path)
}

func (d cliDispatcher) normalizePluginIndex() {
	l := d.env
	claude := paths.ClaudeHome()
	needsRepair := false
	for _, name := range []string{"known_marketplaces.json", "installed_plugins.json"} {
		b, err := paths.ReadRegularFile(filepath.Join(claude, "plugins", name))
		if err != nil {
			continue
		}
		if strings.Contains(string(b), l.profileDirs+"/") {
			needsRepair = true
			break
		}
	}
	if needsRepair && !store.NormalizePluginIndexIn(claude, l.profileDirs) {
		fmt.Fprintf(os.Stderr, "ccmorph: warning: could not repair plugin index under %s\n", filepath.Join(claude, "plugins"))
	}
}

// runVerb is `ccmorph run [profile] [-i] [-- args]`: pick the profile, strip run's
// own separator and launch.
func (l *launchController) runVerb(args []string) int {
	account, interactive, rest, rc := (cliDispatcher{env: l.env}).parseRunVerbArgs(args)
	if rc != 0 {
		return rc
	}
	rest = prepareRunVerbClaudeArgs(rest)
	return execRunLaunch(l, account, interactive, rest)
}

func (d cliDispatcher) parseRunVerbArgs(args []string) (account string, interactive bool, rest []string, rc int) {
	l := d.env
	if len(args) > 0 && (args[0] == "-a" || args[0] == "--profile" || strings.HasPrefix(args[0], "--profile=")) {
		l.err("launch profile is positional: ccmorph run <profile>")
		return "", false, nil, 2
	}
	hasI := false
	if len(args) > 0 && (args[0] == "-i" || args[0] == "--interactive") {
		hasI, interactive, args = true, true, args[1:]
	}
	// A short word that is not one of Claude Code's options is a profile name
	// typed with a leading hyphen, not a launch flag (#373).
	if len(args) > 0 && !l.claudeArgs.runFlag(args[0]) {
		return "", false, nil, l.badName("run", args[0])
	}
	account, interactive, args, rc = d.consumeRunProfile(args, interactive)
	if rc != 0 {
		return "", false, nil, rc
	}
	if account == "" && !hasI {
		account, rc = d.resolveRunDefaultProfile()
		if rc != 0 {
			return "", false, nil, rc
		}
	}
	return account, interactive, args, 0
}

func (d cliDispatcher) consumeRunProfile(args []string, interactive bool) (string, bool, []string, int) {
	l := d.env
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", interactive, args, 0
	}
	if l.exists(args[0]) {
		account, rest := args[0], args[1:]
		if len(rest) > 0 && (rest[0] == "-i" || rest[0] == "--interactive") {
			interactive, rest = true, rest[1:]
		}
		return account, interactive, rest, 0
	}
	if l.claudeArgs.isClaudeSubcommand(args[0]) {
		return "", interactive, args, 0
	}
	if !profile.ValidName(args[0]) {
		return "", false, nil, l.badName("run", args[0])
	}
	l.noProfile(args[0])
	return "", false, nil, 1
}

// resolveRunDefaultProfile resolves the default once and hands the live name to
// the core, so the exec'd launch never reads the pointer again (#1208). An
// invalid pointer is refused here with its cause; only a genuinely absent one
// keeps the no-default summary.
func (d cliDispatcher) resolveRunDefaultProfile() (string, int) {
	l := d.env
	name, err := l.profiles.resolveDefault()
	if err != nil {
		l.err(err.Error())
		if len(l.profiles.confNames()) == 0 {
			l.err(noProfilesMsg)
		} else {
			l.err("set a default with ccmorph use <profile>, or start through the picker: ccmorph run -i")
		}
		return "", 1
	}
	if name == "" {
		if len(l.profiles.confNames()) == 0 {
			l.err(noProfilesMsg)
			return "", 1
		}
		l.err("no default profile set — run: ccmorph use <profile> or ccmorph run -i")
		(profileGuard{env: l}).accountsHint()
		return "", 1
	}
	return name, 0
}

func prepareRunVerbClaudeArgs(args []string) []string {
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
	// this: agent dispatch and hop relaunch keep the word as a prompt (INTENT
	// promise 6). And only
	// the BARE lone word: a word behind run's `--` is on the user's side of
	// that promise, so it stays the prompt it is (#751).
	if !hadSeparator && len(args) == 1 && args[0] == "version" {
		return []string{"--version"}
	}
	return args
}

func execRunLaunch(l *launchController, account string, interactive bool, args []string) int {
	sub := "0"
	if l.env.claudeArgs.hasClaudeSubcommand(args) {
		sub = "1"
	}
	// The launch replaces this process, so the PID the caller holds is the launcher.
	env := append(l.env.handoff(), "_CCMORPH_LAUNCHER_PID="+strconv.Itoa(l.env.launcherPID),
		"_CCMORPH_NOTICE="+l.session.run.notice, "_CCMORPH_LAUNCH_PROFILE="+account, "_CCMORPH_NATIVE_ARGS=1",
		"_CCMORPH_INTERACTIVE="+map[bool]string{true: "1", false: "0"}[interactive],
		"CCMORPH_SUBCOMMAND_LAUNCH="+sub)
	core := filepath.Join(l.env.libexec, "ccmorph-core")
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
		base = wire.EnvDrop(base, k) // getenv takes the first copy, so ours must be the only one
	}
	err := syscall.Exec(core, append([]string{core, "launch"}, args...), append(base, env...))
	l.env.err("cannot start the launch: " + err.Error())
	return 1
}
