package cli

import (
	"errors"
	"fmt"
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

// routerSubHelp maps router subcommands with their own help pages. Kept out of
// dispatch's switch cases because TestDispatchAnswersExactlyTheListedVerbs
// inspects dispatch's AST for top-level CLI verbs.
var routerSubHelp = map[string]string{
	"dispatch": router.TaskHelp,
	"set":      router.SetHelp,
	"task":     router.TaskHelp,
}

// cliDispatcher owns top-level help, arity, state-dir hardening, and run-verb
// argument parsing before a command executes.
type cliDispatcher struct{ env *runtimeEnv }

// sharedClaudeVerbs are ccmorph commands Claude Code also defines.
var sharedClaudeVerbs = map[string]bool{"doctor": true, "update": true}

// ownVerbs win over any Claude Code verb of the same name.
func ownVerbs() map[string]bool {
	verbs := make(map[string]bool)
	for word := range commandArity {
		if !sharedClaudeVerbs[word] {
			verbs[word] = true
		}
	}
	return verbs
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
		if helpAsked(args[1:]) {
			return (&verbCLI{env: l.env}).usage("version")
		}
		if len(args) > 1 {
			return (profileGuard{env: l.env}).extraArg("version", args[1])
		}
		fmt.Println("ccmorph " + l.env.version)
		return 0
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
	case "update", "uninstall":
		return l.packageInstructions(first)
	case "doctor":
		return (&doctorRunner{env: l.env}).doctorVerb(args[1:])
	}
	// These verbs can diagnose or bypass an invalid pointer, or replace it with use.
	if !d.secureDirs(first == "list" || first == "use" || first == "run") {
		l.env.err("cannot secure ccmorph directories")
		return 1
	}
	if _, ok := commandArity[first]; ok {
		return l.verb(args)
	}
	if first == "_menu" || first == "_ui" {
		return l.verb(args)
	}
	return dispatchInternal(l, first, args)
}

func dispatchInternal(l *launchController, first string, args []string) int {
	switch first {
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
	n, public := commandArity[first]
	if !public || n < 0 {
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

// unknown never treats an unrecognized command as a launch.
func (l *launchController) unknown(first string, args []string) int {
	if strings.HasPrefix(first, "-") {
		l.env.err("unknown option '" + first + "'. Launch flags go after the verb: ccmorph run " + first)
		return 1
	}
	l.env.err("unknown command '" + first + "'. Run: ccmorph --help")
	if l.env.exists(first) {
		fmt.Fprintln(os.Stderr, "  To launch that profile: ccmorph run "+first)
	}
	if profile.ValidName(first) {
		(profileGuard{env: l.env}).accountsHint()
	}
	return 1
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
	args = prepareRunVerbClaudeArgs(rest)
	sub := "0"
	if l.env.claudeArgs.hasClaudeSubcommand(args) {
		sub = "1"
	}
	core := filepath.Join(l.env.libexec, "ccmorph-core")
	// When the configured core is this same executable (the normal case for
	// `ccmorph run`), stay in-process: same PID, no extra execve, and the
	// process keeps its `ccmorph` name (so tmux/ps never see `ccmorph-core`).
	// A different target (a test stub or a redirected CCMORPH_LIB_DIR install)
	// still execs that binary.
	if exe, err := os.Executable(); err == nil && paths.SameFile(exe, core) {
		os.Setenv("CCMORPH_SUBCOMMAND_LAUNCH", sub)
		launchEnv := *l.env
		launchEnv.profiles = profileStore{env: &launchEnv, cache: &cacheState{}}
		launch := newLaunchController(&launchEnv)
		launch.request = &launchRequest{profile: account, interactive: interactive, native: true}
		launch.session.run.notice = l.session.run.notice
		return launch.launchMain(args)
	}
	// Only a different executable needs the environment handoff.
	env := append(l.env.handoff(), "_CCMORPH_LAUNCHER_PID="+strconv.Itoa(l.env.launcherPID),
		"_CCMORPH_NOTICE="+l.session.run.notice, "_CCMORPH_LAUNCH_PROFILE="+account, "_CCMORPH_NATIVE_ARGS=1",
		"_CCMORPH_INTERACTIVE="+map[bool]string{true: "1", false: "0"}[interactive],
		"CCMORPH_SUBCOMMAND_LAUNCH="+sub)
	base := os.Environ()
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		base = wire.EnvDrop(base, k) // getenv takes the first copy, so ours must be the only one
	}
	err := syscall.Exec(core, append([]string{core, "launch"}, args...), append(base, env...))
	l.env.err("cannot start the launch: " + err.Error())
	return 1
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
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch {
		case l.exists(args[0]):
			account, args = args[0], args[1:]
			if len(args) > 0 && (args[0] == "-i" || args[0] == "--interactive") {
				interactive, args = true, args[1:]
			}
		case l.claudeArgs.isClaudeSubcommand(args[0]):
			// Leave native subcommands in the forwarded argv.
		case !profile.ValidName(args[0]):
			return "", false, nil, l.badName("run", args[0])
		default:
			l.noProfile(args[0])
			return "", false, nil, 1
		}
	}
	if account == "" && !hasI {
		account, rc = d.resolveRunDefaultProfile()
		if rc != 0 {
			return "", false, nil, rc
		}
	}
	return account, interactive, args, 0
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
