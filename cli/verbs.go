package cli

import (
	"encoding/json"
	"fmt"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/shim"
	"os"
	"path/filepath"
	"strings"

	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/paths"
)

// Verb is `ccmorph-core cli <verb> [args]`: the `ccmorph` verbs that run in the
// core. Entry, or the test library's dispatcher, calls it.
func Verb(args []string) int {
	l := fromEnv()
	l.theme()
	if len(args) == 0 {
		return 2
	}
	if args[0] == "main" {
		// Reject a malformed add before dispatch provisions state. Help
		// still wins, and an empty name can still open the interactive prompt.
		if len(args) >= 3 && args[1] == "add" && !helpAsked(args[2:]) {
			name := args[2]
			if len(args) == 3 {
				if name != "" && !profile.ValidName(name) {
					return l.verbs().badName("add", name)
				}
			} else if strings.HasPrefix(name, "-") {
				// Blame the token that took the name slot, not its extra words.
				if name == "--" {
					l.err("unexpected argument '--'")
				} else {
					l.err("unknown option '" + name + "'")
				}
				l.err("usage: " + usageLine("add"))
				return 1
			}
		}
		return l.dispatch(args[1:])
	}
	return l.verbs().verb(args)
}

func (flow *verbFlow) verb(args []string) int {
	switch args[0] {
	case "list":
		return flow.list(args[1:])
	case "use":
		return flow.use(args[1:])
	case "inspect":
		return flow.inspect(args[1:])
	case "models", "_models":
		return flow.l.ctx().models(args[1:])
	case "rm":
		return flow.rm(args[1:])
	case "mv":
		return flow.mv(args[1:])
	case "get", "set":
		return flow.getSet(args[0], args[1:])
	case "_ui":
		return flow.uiVerb(args[1:])
	case "_menu":
		return flow.modelMenu(args[1:])
	case "config":
		return flow.config(args[1:])
	case "add":
		return flow.l.adder().add(args[1:])
	case "login":
		return flow.l.adder().login(args[1:])
	case "hop":
		return flow.l.runner().hop(args[1:])
	case "profile":
		return flow.profileVerb(args[1:])
	case "sessions":
		return flow.sessions(args[1:])
	case "reload":
		return flow.reload(args[1:])
	}
	return auxiliaryVerb(flow.l, args)
}

func auxiliaryVerb(l *launcher, args []string) int {
	switch args[0] {
	case "_slash_prompt":
		// The plugin's UserPromptSubmit hook (#1118). Hidden, like hop's
		// --slash flag: never in help, usage or a public manifest.
		return l.runner().slashPrompt()
	case "quota":
		return l.verbs().quota(args[1:])
	case "_plugin_dirs":
		// Launchers that exec claude themselves (ccmorph-rc) take the session's plugin path from here.
		fmt.Println(pluginDirs(l.libDir))
		return 0
	case "router":
		router.QuotaInput = l.verbs().quotaInput
		return router.Main(args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "serve":
		return l.verbs().serve(args[1:])
	}
	fmt.Fprintln(os.Stderr, "usage: ccmorph-core cli <verb>")
	return 2
}

const priceCacheHint = "Run a `provider` profile with `ccmorph run PROFILE`; its launch refreshes this cache in the background."

func (flow *verbFlow) price(args []string) int {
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
		flow.l.err("usage: " + usageLine("models price"))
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
				flow.l.err(err.Error())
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
			flow.l.err(err.Error())
			return 1
		}
	}
	return 0
}

// confNames is "$_CCMORPH_DIR"/*.conf(N), by name.
func (flow *verbFlow) confNames() []string {
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(flow.l.dir), "*.conf"))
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
func (flow *verbFlow) hasConfName(name string) bool {
	for _, n := range flow.confNames() {
		if n == name {
			// A directory spelled like a conf is not one, exactly as for a
			// valid name: rm and mv never reach through to it.
			fi, err := os.Lstat(flow.l.conf(name))
			return err == nil && !fi.IsDir()
		}
	}
	return false
}

func (flow *verbFlow) active() string {
	name, ok := flow.l.readActive()
	if !ok {
		return ""
	}
	return name
}

// accountModel is _ccm_account_model: the profile's saved model, never written.
func (flow *verbFlow) accountModel(name string) string {
	v, rc := flow.l.configStoreQ("get", name, "model")
	if rc != 0 || strings.ContainsAny(v, "\n\r") {
		return ""
	}
	return v
}

// modelSource is the conf's model_source marker; "" when none or unreadable.
func (flow *verbFlow) modelSource(name string) string {
	v, rc := flow.l.configStoreQ("get", name, "model_source")
	if rc != 0 {
		return ""
	}
	return v
}

// modelOrigin is where the profile's shown model came from, in every screen's words (#862).
func (flow *verbFlow) modelOrigin(name string) string { return ops.ModelOrigin(flow.modelSource(name)) }

func (flow *verbFlow) accountsHint() {
	if names := flow.confNames(); len(names) > 0 {
		flow.l.err("profiles: " + strings.Join(names, " "))
	}
}

// noProfileMsg is the one answer every verb gives a name with no .conf: the
// profiles that do exist, or how to make the first.
func (flow *verbFlow) noProfileMsg(name string) string {
	if twin := flow.l.caseTwin(name); twin != "" {
		return "no profile '" + name + "'. Did you mean '" + twin + "'? Profile names match letter case exactly."
	}
	if names := flow.confNames(); len(names) > 0 {
		return "no profile '" + name + "'. Profiles: " + strings.Join(names, " ")
	}
	return "no profile '" + name + "'. " + noProfilesMsg
}

func (flow *verbFlow) noProfile(name string) { flow.l.err(flow.noProfileMsg(name)) }

// badNameMsg is profile.BadNameMsg plus the profiles that do exist, when any:
// one line, the same from every verb, and the list that spots a typo the way
// the no-profile reply does (#228, #373).
func (flow *verbFlow) badNameMsg(name string) string {
	return flow.nameRefusal(profile.BadNameMsg(name))
}

// rmBadNameMsg is badNameMsg in rm's voice: rm takes the legacy range, so the
// length reason names the bound rm applies (#551).
func (flow *verbFlow) rmBadNameMsg(name string) string {
	return flow.nameRefusal(profile.RemovableBadNameMsg(name))
}

// nameRefusal appends the profiles that do exist, when any, so a refusal's one
// line spots a typo the way the no-profile reply does. A name the validator
// refuses is not among them: a message that will not touch a name must not
// call it a profile in the same breath (GH-915).
func (flow *verbFlow) nameRefusal(msg string) string {
	var names []string
	for _, n := range flow.confNames() {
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
func (flow *verbFlow) badName(verb, name string) int {
	return flow.refuseName(verb, name, flow.badNameMsg)
}

// rmBadName is badName for the one verb whose name rule is wider than
// ValidName's: the refusal names rm's own bound (#551).
func (flow *verbFlow) rmBadName(verb, name string) int {
	return flow.refuseName(verb, name, flow.rmBadNameMsg)
}

// refuseName prints a name refusal and is the exit it gives.
func (flow *verbFlow) refuseName(verb, name string, msg func(string) string) int {
	if name == "" {
		flow.l.err("usage: " + usageLine(verb))
		return 1
	}
	flow.l.err(msg(name))
	return 1
}

// judgeProfile is the refusal pair a verb's preamble ends with: the word that
// can never be a name, then the name no profile answers to. The chooser a verb
// opens before it stays the verb's own — where the menu appears is each verb's
// pinned behaviour — but the refusals are the same words from every verb.
func (flow *verbFlow) judgeProfile(name, verb string) bool {
	if !profile.ValidName(name) {
		flow.badName(verb, name)
		return false
	}
	if !flow.l.exists(name) {
		flow.noProfile(name)
		return false
	}
	return true
}

// requireProfile is the verb preamble: the profile chooser a left-out or -i
// slot opens, limited to types when given, then judgeProfile's refusals.
func (flow *verbFlow) requireProfile(name *string, verb string, types ...string) bool {
	if *name == "" || interactive(*name) {
		picked, ok := flow.menuProfile(types...)
		if !ok {
			return false
		}
		*name = picked
	}
	return flow.judgeProfile(*name, verb)
}

func (flow *verbFlow) list(args []string) int {
	// `list` has no options, so a word after it (a --json that never existed,
	// say) was silently ignored and read as success (#268). Name it instead.
	if len(args) > 0 {
		flow.l.err("list takes no arguments: '" + args[0] + "'")
		return 2
	}
	// The same description walk the profile menu renders from (#489): the
	// kind, the detail under it and the marks are decided once, so a profile
	// reads the same here as it does in the picker — a provider profile with
	// no saved model says Browser login, and a private one carries the mark.
	// What stays list's own is the paint, via kindColour below.
	// One validated resolve names the default: a stale or invalid pointer
	// marks no row and stays off stderr, so the listing itself is still the
	// answer (#1208).
	active, _ := flow.l.resolveDefault()
	descs, skipped := flow.describeProfiles(active, nil, nil)
	for _, d := range descs {
		marker, nameFmt := " ", d.name
		if d.active {
			marker, nameFmt = flow.l.colors.accent+"*"+flow.l.colors.reset, flow.l.colors.bold+d.name+flow.l.colors.reset
		}
		label := flow.kindColour(d) + d.kind + flow.l.colors.reset
		if d.detail != "" {
			label += flow.l.colors.dim + ": " + d.detail + flow.l.colors.reset
		}
		if d.private {
			// Marked where profiles are listed; inspect and doctor say what the
			// mark means (#292).
			label += " " + flow.l.colors.yellow + "· private" + flow.l.colors.reset
		}
		fmt.Printf(" %s %s (%s)\n", marker, nameFmt, label)
	}
	// A home whose only profile was skipped is not empty: the skip line already
	// named the fault and its repair, so the empty-home summary would be a
	// second, false answer (GH-839).
	if len(descs) == 0 && skipped == 0 {
		fmt.Println(flow.l.colors.dim + noProfilesMsg + flow.l.colors.reset)
	}
	// With profiles to run and no live default among them, say so and name the
	// repair: the screen people read for "which runs by default?" must never
	// stay silent about it (#1208). A truly empty home keeps its add line above.
	if len(descs) > 0 && active == "" {
		fmt.Println(flow.l.colors.dim + "no default set — ccmorph use <name>" + flow.l.colors.reset)
	}
	return 0
}

// kindColour is `list`'s per-kind paint — the one deliberate difference from
// the profile menu (#489): the menu renders every kind in its single grey
// theme, while `list`, a screen of its own, colours each kind so the types
// read at a glance. The words come from the shared walk either way.
func (flow *verbFlow) kindColour(d profileDesc) string {
	switch d.typ {
	case "token":
		return flow.l.colors.yellow
	case "provider":
		return flow.l.colors.accent
	default:
		return flow.l.colors.cyan
	}
}

// revealCredential is the one path a stored secret reaches stdout: resolved,
// refused when empty, warned about on stderr, then printed. verb names the
// command the person typed, so the warning says which read is revealing it
// (get reading the api_key field). The warning is on stderr so command
// substitution still captures only the value.
func (flow *verbFlow) revealCredential(verb, name string) int {
	f, ok := flow.l.readRaw(name)
	if !ok {
		return 1
	}
	c := credOf(f)
	if c == "" {
		flow.l.err("'" + name + "' is " + profile.KindPhrase(f["type"], f["provider"]) + " profile and stores no credential here")
		flow.l.err("sign in again: ccmorph login " + name)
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

func (flow *verbFlow) use(args []string) int {
	if len(args) == 0 || args[0] == "" {
		// The pointer is answered once, and only a live profile is the answer:
		// a stale or invalid one is a refusal with a cause, never an exit-0
		// summary that reads as though no default was ever set (#1208).
		name, err := flow.l.resolveDefault()
		if err != nil {
			flow.l.err(err.Error())
			return 1
		}
		if name != "" {
			fmt.Println(flow.l.colors.bold + name + flow.l.colors.reset)
		} else if names := flow.confNames(); len(names) == 0 {
			// #368: a fresh install hears the one sentence every command gives,
			// not the command it just typed with no profile to name.
			fmt.Println(flow.l.colors.dim + noProfilesMsg + flow.l.colors.reset)
		} else {
			// #368: profiles exist but none is the default, so the answer names
			// the profiles to choose from, never the command just typed.
			fmt.Println(flow.l.colors.dim + "No default set. Profiles: " + strings.Join(names, " ") + flow.l.colors.reset)
		}
		return 0
	}
	name := args[0]
	if !flow.requireProfile(&name, "use") {
		return 1
	}
	f, ok := flow.l.read(name)
	if !ok || !flow.l.runner().setupDir(name, f["type"], liveSilent) {
		return 1
	}
	if !flow.l.runner().prepare(name, f["prepare_cmd"]) {
		return 1
	}
	if err := atomicWrite(filepath.Join(flow.l.dir, "active"), name+"\n"); err != nil {
		flow.l.err("could not set default profile")
		return 1
	}
	fmt.Println(flow.l.colors.accent + "Default set" + flow.l.colors.reset + " to " + flow.l.colors.bold + name + flow.l.colors.reset)
	return 0
}

// atomicWrite is _ccm_atomic_write_unlocked: a 0600 temp beside the target, renamed over it.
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
func (flow *verbFlow) modelMenu(args []string) int {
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
	if !flow.judgeProfile(name, "models") {
		return 1
	}
	v, ok := flow.pickValue("model", name)
	if !ok {
		return 1
	}
	fmt.Println(v)
	return 0
}
