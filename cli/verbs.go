package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/proc"
)

// Verb is `ccmorph-core cli <verb> [args]`: the `ccmorph` verbs that run in the
// core. Entry, or the test library's dispatcher, calls it.
func Verb(args []string) int {
	if len(args) == 0 {
		return 2
	}
	if args[0] == "main" {
		rest, ok := extractHomeFlag(args[1:], os.Stderr)
		if !ok {
			return 2
		}
		args = append([]string{"main"}, rest...)
	}
	l := newLauncherFromEnv()
	l.env.theme()
	if args[0] == "main" {
		// Reject a malformed add before dispatch provisions state. Help
		// still wins, and an empty name can still open the interactive prompt.
		if len(args) >= 3 && args[1] == "add" && !helpAsked(args[2:]) {
			name := args[2]
			if len(args) == 3 {
				if name != "" && !profile.ValidName(name) {
					return l.env.badName("add", name)
				}
			} else if strings.HasPrefix(name, "-") {
				// Blame the token that took the name slot, not its extra words.
				if name == "--" {
					l.env.err("unexpected argument '--'")
				} else {
					l.env.err("unknown option '" + name + "'")
				}
				l.env.err("usage: " + usageLine("add"))
				return 1
			}
		}
		return l.dispatch(args[1:])
	}
	return l.verb(args)
}

func (l *launchController) verb(args []string) int {
	switch args[0] {
	case "hop":
		return (hopFlow{env: l.env, routes: l.session.routes}).hop(args[1:])
	case "reload":
		return l.reload(args[1:])
	case "_slash_prompt":
		// The plugin's UserPromptSubmit hook (#1118); not a public verb.
		return l.session.slashPrompt()
	}
	return (&verbCLI{env: l.env}).verb(args)
}

func (flow *verbCLI) verb(args []string) int {
	verb, rest := args[0], args[1:]
	switch verb {
	case "list":
		return flow.list(rest)
	case "use":
		return flow.use(rest)
	case "inspect":
		return flow.inspect(rest)
	case "rm":
		return flow.rm(rest)
	case "mv":
		return flow.mv(rest)
	case "_ui":
		return flow.uiVerb(rest)
	case "profile":
		return flow.profileVerb(rest)
	case "sessions":
		return (&liveSessions{env: flow.env}).sessions(rest)
	case "serve":
		return flow.serve(rest)
	}
	return flow.auxiliaryVerb(verb, rest)
}

func (flow *verbCLI) auxiliaryVerb(verb string, args []string) int {
	env := flow.env
	switch verb {
	case "get", "set":
		return (&configFlow{env: env}).getSet(verb, args)
	case "_menu":
		return (&configFlow{env: env}).modelMenu(args)
	case "config":
		return (&configFlow{env: env}).config(args)
	case "add":
		return (&addWizard{env: env}).add(args)
	case "login":
		return (&addWizard{env: env}).login(args)
	case "models", "_models":
		return (&contextProjector{env: env}).models(args)
	case "quota":
		return (&contextProjector{env: env}).quota(args)
	case "_plugin_dirs":
		// Launchers that exec Claude themselves take the session's plugin path here.
		fmt.Println(env.pluginDirs())
		return 0
	case "router":
		return router.Main(args, os.Stdin, os.Stdout, os.Stderr, (&contextProjector{env: env}).quotaInput)
	}
	fmt.Fprintln(os.Stderr, "usage: ccmorph-core cli <verb>")
	return 2
}

const priceCacheHint = "Run a `provider` profile with `ccmorph run PROFILE`; its launch refreshes this cache in the background."

func (flow *verbCLI) price(args []string) int {
	models := make([]string, 0, len(args))
	asJSON := false
	for _, arg := range args {
		if arg == "--json" {
			asJSON = true
		} else {
			models = append(models, arg)
		}
	}
	if len(models) == 0 {
		flow.env.err("usage: " + usageLine("models price"))
		return 2
	}
	book := shim.CachedOwnedPriceBook("")
	type jsonPriceResult struct {
		Cache  string                     `json:"cache"`
		Hint   string                     `json:"hint"`
		Prices map[string]shim.ModelPrice `json:"prices"`
	}
	prices := map[string]shim.ModelPrice{}
	if !book.HasCachedPrices() {
		if asJSON {
			result := jsonPriceResult{Cache: "empty", Hint: priceCacheHint, Prices: prices}
			if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
				flow.env.err(err.Error())
				return 1
			}
		} else {
			fmt.Printf("No cached model prices. %s\n", priceCacheHint)
			for _, model := range models {
				fmt.Printf("%s  no cached price\n", model)
			}
		}
		return 0
	}
	for _, model := range models {
		mp, ok := book.LookupPrice(model)
		if asJSON {
			if ok {
				prices[model] = mp
			}
		} else if ok {
			fmt.Printf("%s  $%v/$%v per 1M tokens\n", model, mp.Input, mp.Output)
		} else {
			fmt.Printf("%s  unpriced\n", model)
		}
	}
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(prices); err != nil {
			flow.env.err(err.Error())
			return 1
		}
	}
	return 0
}

// confNames is "$_CCMORPH_DIR"/*.conf(N), by name.
func (flow *profileStore) confNames() []string {
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(flow.env.dir), "*.conf"))
	var names []string
	for _, c := range confs {
		names = append(names, strings.TrimSuffix(filepath.Base(c), ".conf"))
	}
	return names
}

// hasConfName reports whether name is exactly one of the .conf files the
// scanner lists, however the validator judges that name. It is how rm and mv
// recognise the skipped conf every listing prints a repair hint for (GH-915):
// the name reaches a path only after being matched against the scanner's own
// directory entries, so it can never carry a separator.
func (flow *profileStore) hasConfName(name string) bool {
	for _, n := range flow.confNames() {
		if n == name {
			// A directory spelled like a conf is not one, exactly as for a
			// valid name: rm and mv never reach through to it.
			fi, err := os.Lstat(flow.env.conf(name))
			return err == nil && !fi.IsDir()
		}
	}
	return false
}

func (flow *profileStore) active() string {
	name, ok := flow.readActive()
	if !ok {
		return ""
	}
	return name
}

// accountModel reads the profile's saved model without changing it.
func (flow *profileStore) accountModel(name string) string {
	v, rc := flow.configStoreQ(name, "model")
	if rc != 0 || strings.ContainsAny(v, "\n\r") {
		return ""
	}
	return v
}

// profileGuard formats profile-name, missing-profile and argument refusals.
type profileGuard struct{ env *runtimeEnv }

// extraArg refuses a word beyond what the command takes, naming it.
func (g profileGuard) extraArg(verb, word string) int {
	g.env.err("unexpected argument '" + word + "'")
	g.env.err("usage: " + usageLine(verb))
	return 2
}

// modelSource is the conf's model_source marker; "" when none or unreadable.
func (g profileGuard) modelSource(name string) string {
	v, rc := g.env.profiles.configStoreQ(name, "model_source")
	if rc != 0 {
		return ""
	}
	return v
}

// modelOrigin is where the profile's shown model came from, in every screen's words (#862).
func (g profileGuard) modelOrigin(name string) string {
	return ops.ModelOrigin(g.modelSource(name))
}

func (g profileGuard) accountsHint() {
	if names := g.env.profiles.confNames(); len(names) > 0 {
		g.env.err("profiles: " + strings.Join(names, " "))
	}
}

// noProfileMsg is the one answer every verb gives a name with no .conf: the
// profiles that do exist, or how to make the first.
func (g profileGuard) noProfileMsg(name string) string {
	if conf := filepath.Join(g.env.dir, name+".conf"); paths.Lexists(conf) && !paths.IsRegular(conf) {
		return conf + " is not a regular file"
	}
	if twin := g.env.profiles.caseTwin(name); twin != "" {
		return "no profile '" + name + "'. Did you mean '" + twin + "'? Profile names match letter case exactly."
	}
	if names := g.env.profiles.confNames(); len(names) > 0 {
		return "no profile '" + name + "'. Profiles: " + strings.Join(names, " ")
	}
	return "no profile '" + name + "'. " + noProfilesMsg
}

func (flow *runtimeEnv) noProfile(name string) { flow.err(profileGuard{env: flow}.noProfileMsg(name)) }

// badNameMsg is profile.BadNameMsg plus the profiles that do exist, when any:
// one line, the same from every verb, and the list that spots a typo the way
// the no-profile reply does (#228, #373).
func (g profileGuard) badNameMsg(name string) string {
	return g.nameRefusal(profile.BadNameMsg(name))
}

// rmBadNameMsg is badNameMsg in rm's voice: rm takes the legacy range, so the
// length reason names the bound rm applies (#551).
func (g profileGuard) rmBadNameMsg(name string) string {
	return g.nameRefusal(profile.RemovableBadNameMsg(name))
}

// nameRefusal appends the profiles that do exist, when any, so a refusal's one
// line spots a typo the way the no-profile reply does. A name the validator
// refuses is not among them: a message that will not touch a name must not
// call it a profile in the same breath (GH-915).
func (g profileGuard) nameRefusal(msg string) string {
	var names []string
	for _, n := range g.env.profiles.confNames() {
		if profile.ValidName(n) {
			names = append(names, n)
		}
	}
	if len(names) > 0 {
		msg += ". Profiles: " + strings.Join(names, " ")
	}
	return msg
}

// badName is the refusal a verb gives a word that can never be a profile name
// (#373). A name left out is a usage fault, not a bad word.
func (flow *runtimeEnv) badName(verb, name string) int {
	g := profileGuard{env: flow}
	return g.refuseName(verb, name, g.badNameMsg)
}

// rmBadName is badName for the one verb whose name rule is wider than
// ValidName's: the refusal names rm's own bound (#551).
func (g profileGuard) rmBadName(verb, name string) int {
	return g.refuseName(verb, name, g.rmBadNameMsg)
}

// refuseName prints a name refusal and is the exit it gives.
func (g profileGuard) refuseName(verb, name string, msg func(string) string) int {
	if name == "" {
		g.env.err("usage: " + usageLine(verb))
		return 1
	}
	g.env.err(msg(name))
	return 1
}

// judgeProfile is the refusal pair a verb's preamble ends with: the word that
// can never be a name, then the name no profile answers to. The chooser a verb
// opens before it stays the verb's own — where the menu appears is each verb's
// pinned behaviour — but the refusals are the same words from every verb.
func (flow *runtimeEnv) judgeProfile(name, verb string) bool {
	if !profile.ValidName(name) {
		flow.badName(verb, name)
		return false
	}
	if !flow.exists(name) {
		flow.noProfile(name)
		return false
	}
	return true
}

func (flow *verbCLI) list(args []string) int {
	// `list` has no options, so a word after it (a --json that never existed,
	// say) was silently ignored and read as success (#268). Name it instead.
	if len(args) > 0 {
		flow.env.err("list takes no arguments: '" + args[0] + "'")
		return 2
	}
	// The same description walk the profile menu renders from (#489): the
	// kind, the detail under it and the marks are decided once, so a profile
	// reads the same here as it does in the picker — a provider profile with
	// no saved model says Browser login, and a private one carries the mark.
	// What stays list's own is the paint, via kindColour below.
	active, activeErr := flow.env.profiles.resolveDefault()
	descs, skipped := (&configFlow{env: flow.env}).describeProfiles(active, nil, nil)
	for _, d := range descs {
		settings := flow.env.profileLayer(d.name)
		if err := store.ValidateSettingsFile(settings); err != nil && (!errors.Is(err, os.ErrNotExist) || paths.Lexists(settings)) {
			flow.env.warn(fmt.Sprintf("warning: profile %q: %v", d.name, err))
		}
		marker, nameFmt := " ", d.name
		if d.active {
			marker, nameFmt = flow.env.colors.accent+"*"+flow.env.colors.reset, flow.env.colors.bold+d.name+flow.env.colors.reset
		}
		label := kindColour(flow.env.colors, d) + d.kind + flow.env.colors.reset
		if d.detail != "" {
			label += flow.env.colors.dim + ": " + d.detail + flow.env.colors.reset
		}
		if d.private {
			// Marked where profiles are listed; inspect and doctor say what the
			// mark means (#292).
			label += " " + flow.env.colors.yellow + "· private" + flow.env.colors.reset
		}
		fmt.Printf(" %s %s (%s)\n", marker, nameFmt, label)
	}
	// A home whose only profile was skipped is not empty: the skip line already
	// named the fault and its repair, so the empty-home summary would be a
	// second, false answer (GH-839).
	if len(descs) == 0 && skipped == 0 {
		fmt.Println(flow.env.colors.dim + noProfilesMsg + flow.env.colors.reset)
	}
	// With profiles to run and no live default among them, say so and name the
	// repair: the screen people read for "which runs by default?" must never
	// stay silent about it (#1208). A truly empty home keeps its add line above.
	if activeErr != nil && !errors.Is(activeErr, os.ErrNotExist) {
		fmt.Printf("default is unreadable (%s) — %v\n", filepath.Join(flow.env.dir, "active"), activeErr)
	} else if len(descs) > 0 && active == "" {
		fmt.Println(flow.env.colors.dim + "no default set — ccmorph use <name>" + flow.env.colors.reset)
	}
	return 0
}

// kindColour is `list`'s per-kind paint — the one deliberate difference from
// the profile menu (#489): the menu renders every kind in its single grey
// theme, while `list`, a screen of its own, colours each kind so the types
// read at a glance. The words come from the shared walk either way.
func kindColour(colors palette, d profileDesc) string {
	switch d.typ {
	case "token":
		return colors.yellow
	case "provider":
		return colors.accent
	default:
		return colors.cyan
	}
}

// revealCredential is the one path a stored secret reaches stdout: resolved,
// refused when empty, warned about on stderr, then printed. verb names the
// command the person typed, so the warning says which read is revealing it
// (get reading the api_key field). The warning is on stderr so command
// substitution still captures only the value.
func (flow *verbCLI) revealCredential(verb, name string) int {
	f, ok := flow.env.profiles.readRaw(name)
	if !ok {
		return 1
	}
	c := credOf(f)
	if c == "" {
		flow.env.err("'" + name + "' is " + profile.KindPhrase(f["type"], f["provider"]) + " profile and stores no credential here")
		flow.env.err("sign in again: ccmorph login " + name)
		return 1
	}
	// At the moment of use, say what leaves the screen: the issue's reader
	// took `get --json` for a config dump and pasted the key with it.
	say(fmt.Sprintf("%s: printing a secret for '%s' — do not share or log stdout", verb, name))
	// One line, whatever stdout is: the secret and exactly one newline. The
	// bare value with no newline welded itself to the next thing printed —
	// a shell prompt, another tool's output (GH-971) — and a terminal already
	// turns the newline into the CRLF it needs.
	fmt.Println(c)
	return 0
}

// credOf is the profile's resolved API key, or its token.
func credOf(f map[string]string) string {
	if f["api_key"] != "" {
		return f["api_key"]
	}
	return f["token"]
}

func (flow *verbCLI) use(args []string) int {
	if len(args) == 0 || args[0] == "" {
		// The pointer is answered once, and only a live profile is the answer:
		// a stale or invalid one is a refusal with a cause, never an exit-0
		// summary that reads as though no default was ever set (#1208).
		name, err := flow.env.profiles.resolveDefault()
		if err != nil {
			flow.env.err(err.Error())
			return 1
		}
		if name != "" {
			fmt.Println(flow.env.colors.bold + name + flow.env.colors.reset)
		} else if names := flow.env.profiles.confNames(); len(names) == 0 {
			// #368: a fresh install hears the one sentence every command gives,
			// not the command it just typed with no profile to name.
			fmt.Println(flow.env.colors.dim + noProfilesMsg + flow.env.colors.reset)
		} else {
			// #368: profiles exist but none is the default, so the answer names
			// the profiles to choose from, never the command just typed.
			fmt.Println(flow.env.colors.dim + "No default set. Profiles: " + strings.Join(names, " ") + flow.env.colors.reset)
		}
		return 0
	}
	name := args[0]
	if !(&configFlow{env: flow.env}).requireProfile(&name, "use") {
		return 1
	}
	f, ok := flow.env.profiles.read(name)
	if !ok || !(profileSetup{env: flow.env}).setupProfileDir(name, f["type"], liveSilent) {
		return 1
	}
	if ok, sig := flow.prepareWithSignals(name, f["prepare_cmd"]); !ok {
		if sig != 0 {
			if sig != syscall.SIGQUIT {
				signal.Reset(sig)
				_ = syscall.Kill(os.Getpid(), sig)
				time.Sleep(time.Second)
			}
			return 128 + int(sig)
		}
		return 1
	}
	if err := atomicWrite(filepath.Join(flow.env.dir, "active"), name+"\n"); err != nil {
		flow.env.err("could not set default profile")
		return 1
	}
	fmt.Println(flow.env.colors.accent + "Default set" + flow.env.colors.reset + " to " + flow.env.colors.bold + name + flow.env.colors.reset)
	return 0
}

func (flow *verbCLI) prepareWithSignals(name, cmd string) (bool, syscall.Signal) {
	if cmd == "" {
		return true, 0
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, proc.TermSignals()...)
	defer signal.Stop(sigs)
	done := make(chan struct{})
	var got atomic.Int32
	go func() {
		select {
		case s := <-sigs:
			if sig, ok := s.(syscall.Signal); ok {
				got.Store(int32(sig))
			}
			cancel()
		case <-done:
		}
	}()
	ok := prepare(ctx, flow.env, name, cmd)
	close(done)
	return ok, syscall.Signal(got.Load())
}

// atomicWrite replaces the target by renaming a 0600 temporary file from the
// same directory.
func atomicWrite(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return paths.AtomicWrite(paths.WriteIn{Path: path, Temp: ".ccmorph.tmp.*", Data: []byte(content), Mode: 0o600})
}

// modelMenu is `ccmorph _menu [profile]`: the model picker, chained from the
// profile chooser when no profile is named.
func (flow *configFlow) modelMenu(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "" {
		picked, ok := flow.menuProfile()
		if !ok {
			return 1
		}
		name = picked
	}
	if !flow.env.judgeProfile(name, "models") {
		return 1
	}
	v, ok := flow.pickValue("model", name)
	if !ok {
		return 1
	}
	fmt.Println(v)
	return 0
}
