package cli

import (
	"encoding/json"
	"fmt"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/akleizor/ccmorph/ctxwindow"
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
					return l.badName("add", name)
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
	return l.verb(args)
}

func (l *launcher) verb(args []string) int {
	switch args[0] {
	case "list":
		return l.list(args[1:])
	case "use":
		return l.use(args[1:])
	case "cred":
		return l.cred(args[1:])
	case "inspect":
		return l.inspect(args[1:])
	case "context":
		return l.context(args[1:])
	case "models", "_models":
		return l.models(args[1:])
	case "rm":
		return l.rm(args[1:])
	case "mv":
		return l.mv(args[1:])
	case "get", "set":
		return l.getSet(args[0], args[1:])
	case "_ui":
		return l.uiVerb(args[1:])
	case "_menu":
		return l.modelMenu(args[1:])
	case "config":
		return l.config(args[1:])
	case "add":
		return l.add(args[1:])
	case "login":
		return l.login(args[1:])
	case "hop":
		return l.hop(args[1:])
	case "profile":
		return l.profileVerb(args[1:])
	case "_slash_prompt":
		// The plugin's UserPromptSubmit hook (#1118). Hidden, like hop's
		// --slash flag: never in help, usage or a public manifest.
		return l.slashPrompt()
	case "quota":
		return l.quota(args[1:])
	case "price":
		return l.price(args[1:])
	case "check":
		return l.check(args[1:])
	case "_plugin_dirs":
		// Launchers that exec claude themselves (ccmorph-rc) take the session's plugin path from here.
		fmt.Println(pluginDirs(l.libDir))
		return 0
	case "router":
		router.QuotaInput = l.quotaInput
		return router.Main(args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	fmt.Fprintln(os.Stderr, "usage: ccmorph-core cli <verb>")
	return 2
}

// priceCacheHint is the one next step price prints when it could supply no
// price: it names a real invocation, never a word in backticks that reads as
// a command without being one (#1219). A provider profile is a browser or
// device sign-in through the translator; launching one fills this cache.
const priceCacheHint = "Start a browser or device sign-in profile with ccmorph run <profile> to populate the price cache."

func (l *launcher) price(args []string) int {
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
		l.err("usage: " + usageLine("price"))
		return 2
	}
	book := shim.CachedOwnedPriceBook("")
	type listPrice struct {
		Input  float64 `json:"input"`
		Output float64 `json:"output"`
	}
	type jsonPriceResult struct {
		Cache  string               `json:"cache"`
		Hint   string               `json:"hint"`
		Prices map[string]listPrice `json:"prices"`
	}
	prices := map[string]listPrice{}
	if !book.HasCachedPrices() {
		if asJSON {
			result := jsonPriceResult{Cache: "empty", Hint: priceCacheHint, Prices: prices}
			if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
				l.err(err.Error())
				return 1
			}
		} else {
			fmt.Printf("No cached model prices. %s\n", priceCacheHint)
			for _, model := range models {
				fmt.Printf("%s  no cached price\n", model)
			}
		}
		// No price was supplied: the caller's request went unanswered, and a
		// script must see that without parsing prose (#1219).
		return 1
	}
	matched := false
	for _, model := range models {
		input, output, ok := book.Lookup(model)
		if ok {
			matched = true
		}
		if asJSON {
			if ok {
				prices[model] = listPrice{input, output}
			}
		} else if ok {
			fmt.Printf("%s  $%v/$%v per 1M tokens\n", model, input, output)
		} else {
			fmt.Printf("%s  unpriced\n", model)
		}
	}
	if !matched && !asJSON {
		// A warm cache that prices none of the request is still no answer:
		// print the same real next step the empty cache prints.
		fmt.Printf("No requested model has a cached price. %s\n", priceCacheHint)
	}
	if asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(prices); err != nil {
			l.err(err.Error())
			return 1
		}
	}
	if !matched {
		return 1
	}
	return 0
}

// confNames is "$_CCMORPH_DIR"/*.conf(N), by name.
func (l *launcher) confNames() []string {
	confs, _ := filepath.Glob(filepath.Join(paths.GlobQuote(l.dir), "*.conf"))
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
func (l *launcher) hasConfName(name string) bool {
	for _, n := range l.confNames() {
		if n == name {
			// A directory spelled like a conf is not one, exactly as for a
			// valid name: rm and mv never reach through to it.
			fi, err := os.Lstat(l.conf(name))
			return err == nil && !fi.IsDir()
		}
	}
	return false
}

func (l *launcher) active() string {
	name, ok := l.readActive()
	if !ok {
		return ""
	}
	return name
}

// accountModel is _ccm_account_model: the profile's saved model, never written.
func (l *launcher) accountModel(name string) string {
	v, rc := l.configStoreQ("get", name, "model")
	if rc != 0 || strings.ContainsAny(v, "\n\r") {
		return ""
	}
	return v
}

// modelSource is the conf's model_source marker; "" when none or unreadable.
func (l *launcher) modelSource(name string) string {
	v, rc := l.configStoreQ("get", name, "model_source")
	if rc != 0 {
		return ""
	}
	return v
}

// modelOrigin is where the profile's shown model came from, in every screen's words (#862).
func (l *launcher) modelOrigin(name string) string { return util.ModelOrigin(l.modelSource(name)) }

func providerLabel(p string) string { return profile.ProviderName(p) }

func (l *launcher) accountsHint() {
	if names := l.confNames(); len(names) > 0 {
		l.err("profiles: " + strings.Join(names, " "))
	}
}

// noProfilesMsg is the one sentence a fresh install hears from every command
// that needs a profile, never indented, each command in its own voice. The probe
// core says it too, so the text is owned by ctxwindow.
const noProfilesMsg = ctxwindow.NoProfilesMsg

// noProfileMsg is the one answer every verb gives a name with no .conf: the
// profiles that do exist, or how to make the first. A unique one-edit miss
// among the selectable profiles is asked back by name — a real near-spelling
// check, run over names the chooser would offer (#1219); a tie, a miss, or a
// skipped or invalid conf leaves the plain list, which still spots the typo.
func (l *launcher) noProfileMsg(name string) string {
	if twin := l.caseTwin(name); twin != "" {
		return "no profile '" + name + "'. Did you mean '" + twin + "'? Profile names match letter case exactly."
	}
	if near := oneEditFrom(name, l.selectableNames()); near != "" {
		return "no profile '" + name + "'. Did you mean '" + near + "'?"
	}
	if names := l.confNames(); len(names) > 0 {
		return "no profile '" + name + "'. Profiles: " + strings.Join(names, " ")
	}
	return "no profile '" + name + "'. " + noProfilesMsg
}

// selectableNames is the one walk the profile chooser's row builder makes,
// reduced to the names it would offer: valid spellings whose conf parses.
// Quiet — it never prints a skip notice — and used only to answer a near-miss,
// so a conf the chooser skips can never be suggested.
func (l *launcher) selectableNames() []string {
	var names []string
	for _, n := range l.confNames() {
		if !profile.ValidName(n) {
			continue
		}
		if _, ok := l.readQuiet(n); ok {
			names = append(names, n)
		}
	}
	return names
}

// caseClashMsg names the profile a new or renamed name collides with on a
// volume that ignores letter case. It never offers rm: that would delete the
// other profile.
func caseClashMsg(name, twin string) string {
	return "'" + name + "' clashes with the existing profile '" + twin + "' (the names differ only by letter case). Choose another name."
}

// existsMsg is what add says for a name already taken (#391), one line per
// l.err. It names config, the command that changes a profile. A browser
// sign-in (a Claude account or a provider) is renewed by login and never
// hears rm; any other kind hears rm only as starting over, with what it deletes.
func existsMsg(name, typ string) []string {
	restart := "To start over instead: ccmorph rm " + name + " deletes the profile and its saved credential for good, then ccmorph add " + name
	switch typ {
	case "sub", "provider":
		return []string{
			"'" + name + "' already exists. Sign in to it again: ccmorph login " + name,
			"To change its model or effort: ccmorph config " + name,
		}
	case "apikey":
		return []string{"'" + name + "' already exists. To change its key, endpoint, model or effort: ccmorph config " + name, restart}
	case "token":
		return []string{"'" + name + "' already exists. To replace its token or change its model or effort: ccmorph config " + name, restart}
	}
	return []string{"'" + name + "' already exists. To change it: ccmorph config " + name, restart}
}

func (l *launcher) noProfile(name string) { l.err(l.noProfileMsg(name)) }

// badNameMsg is profile.BadNameMsg plus the profiles that do exist, when any:
// one line, the same from every verb, and the list that spots a typo the way
// the no-profile reply does (#228, #373).
func (l *launcher) badNameMsg(name string) string { return l.nameRefusal(profile.BadNameMsg(name)) }

// rmBadNameMsg is badNameMsg in rm's voice: rm takes the legacy range, so the
// length reason names the bound rm applies (#551).
func (l *launcher) rmBadNameMsg(name string) string {
	return l.nameRefusal(profile.RemovableBadNameMsg(name))
}

// nameRefusal appends the profiles that do exist, when any, so a refusal's one
// line spots a typo the way the no-profile reply does. A name the validator
// refuses is not among them: a message that will not touch a name must not
// call it a profile in the same breath (GH-915).
func (l *launcher) nameRefusal(msg string) string {
	var names []string
	for _, n := range l.confNames() {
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
func (l *launcher) badName(verb, name string) int { return l.refuseName(verb, name, l.badNameMsg) }

// rmBadName is badName for the one verb whose name rule is wider than
// ValidName's: the refusal names rm's own bound (#551).
func (l *launcher) rmBadName(verb, name string) int { return l.refuseName(verb, name, l.rmBadNameMsg) }

// refuseName prints a name refusal and is the exit it gives.
func (l *launcher) refuseName(verb, name string, msg func(string) string) int {
	if name == "" {
		l.err("usage: " + usageLine(verb))
		return 1
	}
	l.err(msg(name))
	return 1
}

// judgeProfile is the refusal pair a verb's preamble ends with: the word that
// can never be a name, then the name no profile answers to. The chooser a verb
// opens before it stays the verb's own — where the menu appears is each verb's
// pinned behaviour — but the refusals are the same words from every verb.
func (l *launcher) judgeProfile(name, verb string) bool {
	if !profile.ValidName(name) {
		l.badName(verb, name)
		return false
	}
	if !l.exists(name) {
		l.noProfile(name)
		return false
	}
	return true
}

// requireProfile is the verb preamble: the profile chooser a left-out or -i
// slot opens, limited to types when given, then judgeProfile's refusals.
func (l *launcher) requireProfile(name *string, verb string, types ...string) bool {
	if *name == "" || interactive(*name) {
		picked, ok := l.menuProfile(types...)
		if !ok {
			return false
		}
		*name = picked
	}
	return l.judgeProfile(*name, verb)
}

func (l *launcher) list(args []string) int {
	// `list` has no options, so a word after it (a --json that never existed,
	// say) was silently ignored and read as success (#268). Name it instead.
	if len(args) > 0 {
		l.err("list takes no arguments: '" + args[0] + "'")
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
	active, _ := l.resolveDefault()
	descs, skipped := l.describeProfiles(active, nil, nil)
	for _, d := range descs {
		marker, nameFmt := " ", d.name
		if d.active {
			marker, nameFmt = l.accent+"*"+l.reset, l.bold+d.name+l.reset
		}
		label := l.kindColour(d) + d.kind + l.reset
		if d.detail != "" {
			label += l.dim + ": " + d.detail + l.reset
		}
		if d.private {
			// Marked where profiles are listed; inspect and doctor say what the
			// mark means (#292).
			label += " " + l.yellow + "· private" + l.reset
		}
		fmt.Printf(" %s %s (%s)\n", marker, nameFmt, label)
	}
	// A home whose only profile was skipped is not empty: the skip line already
	// named the fault and its repair, so the empty-home summary would be a
	// second, false answer (GH-839).
	if len(descs) == 0 && skipped == 0 {
		fmt.Println(l.dim + noProfilesMsg + l.reset)
	}
	// With profiles to run and no live default among them, say so and name the
	// repair: the screen people read for "which runs by default?" must never
	// stay silent about it (#1208). A truly empty home keeps its add line above.
	if len(descs) > 0 && active == "" {
		fmt.Println(l.dim + "no default set — ccmorph use <name>" + l.reset)
	}
	return 0
}

// kindColour is `list`'s per-kind paint — the one deliberate difference from
// the profile menu (#489): the menu renders every kind in its single grey
// theme, while `list`, a screen of its own, colours each kind so the types
// read at a glance. The words come from the shared walk either way.
func (l *launcher) kindColour(d profileDesc) string {
	switch d.typ {
	case "token":
		return l.yellow
	case "provider":
		return l.accent
	default:
		return l.cyan
	}
}

func (l *launcher) cred(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if (name == "" || name == "-i" || name == "--interactive") && isTTY(0) {
		picked, ok := l.menuProfileCred()
		if !ok {
			return 1
		}
		name = picked
	}
	if interactive(name) {
		name = ""
	}
	if !l.judgeProfile(name, "cred") {
		return 1
	}
	f, ok := l.readRaw(name)
	if !ok {
		return 1
	}
	c := credOf(f)
	if c == "" {
		l.err("'" + name + "' is " + profile.KindPhrase(f["type"], f["provider"]) + " profile and stores no credential here")
		l.err("sign in again: ccmorph login " + name)
		return 1
	}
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

func (l *launcher) use(args []string) int {
	if len(args) == 0 || args[0] == "" {
		// The pointer is answered once, and only a live profile is the answer:
		// a stale or invalid one is a refusal with a cause, never an exit-0
		// summary that reads as though no default was ever set (#1208).
		name, err := l.resolveDefault()
		if err != nil {
			l.err(err.Error())
			return 1
		}
		if name != "" {
			fmt.Println(l.bold + name + l.reset)
		} else if names := l.confNames(); len(names) == 0 {
			// #368: a fresh install hears the one sentence every command gives,
			// not the command it just typed with no profile to name.
			fmt.Println(l.dim + noProfilesMsg + l.reset)
		} else {
			// #368: profiles exist but none is the default, so the answer names
			// the profiles to choose from, never the command just typed.
			fmt.Println(l.dim + "No default set. Profiles: " + strings.Join(names, " ") + l.reset)
		}
		return 0
	}
	name := args[0]
	if !l.requireProfile(&name, "use") {
		return 1
	}
	f, ok := l.read(name)
	if !ok || !l.setupDir(name, f["type"], liveSilent) {
		return 1
	}
	var werr error
	l.defaultLock(func() { werr = atomicWrite(filepath.Join(l.dir, "active"), name+"\n") })
	if werr != nil {
		l.err("could not set default profile")
		return 1
	}
	fmt.Println(l.accent + "Default set" + l.reset + " to " + l.bold + name + l.reset)
	return 0
}

// defaultLock runs body with the state root's short default-pointer lock
// held, then releases it. add, rm, mv and use read, compare and write the
// active file as one step, so a promotion computed from a stale read cannot
// stomp a concurrent use (#1219). The lock is taken only around those pointer
// sections — never across a prompt, a picker or a network ask — and only once
// the caller's own profile lock is held. Like every lock ccmorph owns, the
// file is regular, 0600 and owned by this user; a foreign object at the path
// refuses the lock, and a held lock that will not free within the launch
// path's bound runs body unprotected rather than hang the command — the same
// bound-and-continue rule as every other FlockWithin caller.
func (l *launcher) defaultLock(body func()) {
	p := filepath.Join(l.dir, ".default.lock")
	if fi, err := os.Lstat(p); err == nil &&
		(!fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || !ownedByMe(fi)) {
		body() // someone else's object at our lock path: refuse to lock through it
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		body()
		return
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() && ownedByMe(fi) {
		paths.FlockWithin(f, syscall.LOCK_EX) // best-effort; body runs either way
	}
	body()
}

func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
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
	return util.AtomicWrite(path, ".ccmorph.tmp.", []byte(content), 0o600, false)
}

// modelMenu is `ccmorph _menu [profile]`: the model picker, chained from the
// profile chooser when no profile is named.
func (l *launcher) modelMenu(args []string) int {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	if name == "" {
		picked, ok := l.menuProfile()
		if !ok {
			return 1
		}
		name = picked
	}
	if !l.judgeProfile(name, "models") {
		return 1
	}
	v, ok := l.pickValue("model", name)
	if !ok {
		return 1
	}
	fmt.Println(v)
	return 0
}
