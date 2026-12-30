package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/modelid"
)

// settingEditor owns `get` / `set` profile-setting flows.
type settingEditor struct{ env *runtimeEnv }

// getSet is `ccmorph get [profile] [model|effort|base_url|api_key|--json]` and `ccmorph set [profile]
// [model|effort] [value]`. A missing profile, key or value opens its chooser.
func (flow *configFlow) getSet(verb string, args []string) int {
	if verb == "get" && len(args) > 2 {
		return (profileGuard{env: flow.env}).extraArg(verb, args[2])
	}
	if verb == "set" && len(args) > 3 {
		return (profileGuard{env: flow.env}).extraArg(verb, args[3])
	}
	ed := settingEditor{env: flow.env}
	name, args, ok := ed.resolveSettingProfile(verb, args)
	if !ok {
		return 1
	}
	return ed.chooseSetting(verb, name, args)
}

func (ed settingEditor) resolveSettingProfile(verb string, args []string) (string, []string, bool) {
	l := ed.env
	// --json is a flag wherever it stands, so a leading one moves behind the
	// profile slot before any word is read as a profile (#788).
	jsonFirst := false
	if verb == "get" {
		args, jsonFirst = jsonLast(args)
	}
	var name, key string
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) > 1 {
		key = args[1]
	}
	shorthand := settingWord(name) && !explicitKey(verb, key)
	if shorthand {
		// The documented shorthand: the usage line marks the profile optional
		// (`set [profile] [model|effort] [value]`), so a leading model or effort
		// is the setting and the profile is chosen, not required (#788). A key
		// behind it keeps the explicit form reachable for a profile named after
		// a setting: `get model model`, and `get model base_url` for its other
		// fields.
		args = append([]string{""}, args...)
		name = ""
	}
	if (shorthand || jsonFirst) && name == "" {
		// One saved profile is the choice the picker would make; more ask it.
		if names := l.profiles.confNames(); len(names) == 1 {
			name = names[0]
		}
	}
	if !(&configFlow{env: l}).requireProfile(&name, verb) {
		return "", nil, false
	}
	// The chooser's pick takes args[0]'s place whether the menu ran or not —
	// name is args[0] when it did not.
	args = append([]string{name}, args[min(1, len(args)):]...)
	return name, args, true
}

func (ed settingEditor) chooseSetting(verb, name string, args []string) int {
	key := ""
	if len(args) > 1 {
		key = args[1]
	}
	if needsSettingValue(verb, key, args) {
		v, done, rc := ed.pickSettingValue(name, key)
		if done {
			return rc
		}
		args = []string{name, key, v}
	}
	if (key == "" || interactive(key)) && len(args) <= 2 {
		k, rc := ui.Select("native", "Setting — "+name,
			"model\tModel\tDefault model for new sessions\neffort\tEffort\tDefault effort level", "", ops.FzfInstallStep)
		if rc != 0 {
			return 1
		}
		key = k
		args = []string{name, key}
		if verb == "set" {
			v, done, rc := ed.pickSettingValue(name, key)
			if done {
				return rc
			}
			args = append(args, v)
		}
	}
	return ed.applySetting(verb, name, key, args)
}

func needsSettingValue(verb, key string, args []string) bool {
	return verb == "set" && (key == "model" || key == "effort") && (len(args) == 2 || (len(args) > 2 && interactive(args[2])))
}

func (ed settingEditor) pickSettingValue(name, key string) (value string, done bool, rc int) {
	l := ed.env
	var ok bool
	if key == "model" {
		value, ok = (&configFlow{env: l}).pickModelDefault(name)
	} else {
		value, ok = (&configFlow{env: l}).pickValue(key, name)
	}
	if !ok {
		return "", true, 1
	}
	if value == "" {
		// The picker kept a default that was never set: nothing to store.
		return "", true, 0
	}
	return value, false, 0
}

func (ed settingEditor) applySetting(verb, name, key string, args []string) int {
	l := ed.env
	// get is the one public read of a profile, so scripts never parse its .conf;
	// --json adds the tier map ({alias: model}) a launch resolves.
	if verb == "get" && key == "api_key" {
		return (&verbCLI{env: l}).revealCredential("get", name)
	}
	if verb == "get" && (key == "base_url" || key == "--json") {
		return ed.getProfileDetails(name, key)
	}
	if key != "model" && key != "effort" && key != "monthly_budget_usd" {
		if strings.EqualFold(key, "reasoning") {
			// The menus once called this setting reasoning (#367): say the word
			// the commands take, not a usage line whose [model|effort] buries it.
			l.err("the setting is called effort, not reasoning")
		}
		l.err("usage: " + usageLine(verb))
		return 2
	}
	if verb == "get" {
		return ed.getProfileSetting(name, key, args)
	}
	return ed.setProfileSetting(name, key, args)
}

func (ed settingEditor) getProfileDetails(name, key string) int {
	l := ed.env
	f, ok := l.profiles.readRaw(name)
	if !ok {
		return 1
	}
	if key == "--json" {
		return ed.printProfileJSON(name, f)
	}
	if f["base_url"] == "" {
		say(name + ": no base_url — it connects to the provider directly")
		return 0
	}
	fmt.Println(f["base_url"])
	return 0
}

func (ed settingEditor) printProfileJSON(name string, f map[string]string) int {
	l := ed.env
	// The object carries the profile's configuration, never its
	// credential: a key or token here is one paste away from an issue,
	// a CI log or shell history (#1281). Deliberate reveal is
	// `get <profile> api_key`, warned on stderr.
	out := map[string]any{"profile": name, "type": f["type"], "base_url": f["base_url"]}
	if f["type"] == "provider" {
		out["provider"] = f["provider"]
		out["bridge"] = bridge.BridgeDriverForIn(l.dir, f["provider"]).DisplayBinary()
	}
	read, rc := l.profiles.storeRead(name, os.Stderr)
	if rc != 0 {
		return rc
	}
	out["model"], out["effort"] = read.Values["model"], read.Values["effort"]
	if b := strings.TrimSpace(f["monthly_budget_usd"]); b != "" {
		out["monthly_budget_usd"] = b
	}
	// The tier map a launch serves, through resolveTier, so a caller that
	// pins tiers (the Remote Control supervisor) reads them here rather
	// than keeping a second copy that drifts. tiers_route carries only the
	// profile's own conf-declared tier env values (no settings.json
	// fallback), matching _route_env for provider edges.
	tiers := map[string]string{}
	tiersRoute := map[string]string{}
	for _, tier := range modelid.TierWords() {
		if m, ok := resolveTier(tier,
			func(key string) (string, bool) { v, ok := f["env."+key]; return v, ok },
			func(tier string) (string, bool) { return l.profiles.tierAlias(name, tier) }); ok {
			tiers[tier] = m
		}
		if m := strings.TrimSpace(f["env."+modelid.TierEnvKey(tier)]); m != "" {
			tiersRoute[tier] = m
		}
	}
	out["tiers"] = tiers
	out["tiers_route"] = tiersRoute
	if raw := strings.TrimSpace(f["model_map"]); raw != "" {
		var mm map[string]string
		if json.Unmarshal([]byte(raw), &mm) == nil && len(mm) > 0 {
			out["model_map"] = mm
		}
	}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	return 0
}

func (ed settingEditor) getProfileSetting(name, key string, args []string) int {
	l := ed.env
	if len(args) != 2 {
		l.err("usage: " + usageLine("get"))
		return 2
	}
	// The one conf validator every reader shares: a profile `list` would
	// skip must not answer confidently here (GH-839).
	if _, ok := l.profiles.readRaw(name); !ok {
		return 1
	}
	out, rc := l.profiles.configStore("get", name, key)
	if rc != 0 {
		return rc
	}
	if out == "" {
		// Unset is a real state, not a broken one (#268): say so on stderr
		// and keep stdout empty — not even a newline — for scripts. The
		// words after the dash are the shared unsaved-state words (#381):
		// what a launch of this profile does with nothing saved.
		switch key {
		case "model":
			typ, base := "", ""
			if f, ok := l.profiles.readQuiet(name); ok {
				typ, base = f["type"], f["base_url"]
			}
			say(name + ": no model saved — " + ui.UnsavedModelWords(ops.Maskable(typ, base)))
		case "monthly_budget_usd":
			say(name + ": no monthly_budget_usd saved — spend is uncapped")
		default:
			say(name + ": no effort saved — " + ui.UnsavedEffortWords)
		}
		return 0
	}
	fmt.Println(out)
	return 0
}

func (ed settingEditor) setProfileSetting(name, key string, args []string) int {
	l := ed.env
	if len(args) != 3 || args[2] == "" {
		l.err("usage: " + usageLine("set"))
		return 2
	}
	release, ok := (rmFlow{env: l}).acquireLock(name)
	if !ok {
		return 1
	}
	defer release()
	value := args[2]
	clearBudget := key == "monthly_budget_usd" && (value == "0" || strings.EqualFold(value, "none") || strings.EqualFold(value, "off"))
	if !ed.validateSettingSave(name, key, value, clearBudget) {
		return 1
	}
	// unchecked is a save no listing vouched for, in the sentence that says so
	// after the save stands; empty when the save was checked or none was asked
	// for (the saved model kept, a native route, no key to ask with).
	unchecked := ""
	if key == "model" {
		unchecked, ok = ed.checkSettingModel(name, value)
		if !ok {
			return 1
		}
	}
	set := l.profiles.storeArgs("set", name, "")
	switch key {
	case "model":
		set.Change = store.StoreChange{Model: value}
	case "effort":
		set.Change = store.StoreChange{Effort: value}
	case "monthly_budget_usd":
		b := value
		if clearBudget {
			b = ""
		}
		set.Change = store.StoreChange{MonthlyBudget: &b}
	}
	if _, rc := l.profiles.runStore(set, os.Stderr); rc != 0 {
		return 1
	}
	ed.printSettingSaved(name, key, value, unchecked, clearBudget)
	return 0
}

func (ed settingEditor) validateSettingSave(name, key, value string, clearBudget bool) bool {
	l := ed.env
	replacement := value
	if key == "monthly_budget_usd" {
		replacement = strings.TrimSpace(value)
		if clearBudget {
			replacement = ""
		} else if _, err := profile.ParseMonthlyBudget(replacement); err != nil {
			l.err(err.Error())
			return false
		}
	}
	// A set is judged on the conf it will leave behind: overwriting the one
	// value the file refuses is the repair, and every other refusal still
	// stands (GH-839).
	if _, err := l.profiles.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) }); err != nil {
		repairable := (key == "effort" && slices.Contains(profile.Efforts(), value)) || key == "monthly_budget_usd"
		if !repairable {
			l.err(err.Error())
			return false
		}
		if _, rerr := profile.ReadForSave(l.dir, name, true, profile.Defaults(), func(string) {}, map[string]string{key: replacement}); rerr != nil {
			l.err(rerr.Error())
			return false
		}
	}
	return true
}

func (ed settingEditor) checkSettingModel(name, value string) (unchecked string, ok bool) {
	l := ed.env
	// A gateway that answers its listing knows what it serves: an id it does
	// not serve is saved only when the person confirms it, because the
	// alternative is a session that fails at its first message (#267). A
	// listing that cannot be read adjudicates nothing, so the save proceeds —
	// but says it went unchecked, the way the add says a key it could not ask
	// about was not checked (gh728). The model already saved is not judged
	// again: keeping it changes nothing (#279).
	if f, ok := l.profiles.read(name); ok && value != l.profiles.accountModel(name) && f["type"] == "apikey" && !util.NativeBase(f["base_url"]) && strings.TrimSpace(f["api_key"]) != "" {
		listing, status, answered := ops.ListingReply(f["base_url"], f["api_key"])
		shown := profile.RedactURL(f["base_url"])
		switch {
		case !answered:
			unchecked = shown + " did not answer, so the model was not checked"
		case status != 0:
			unchecked = fmt.Sprintf("%s answered HTTP %d, so the model was not checked", shown, status)
		default:
			// An answer that is no listing (an empty 204, {}, a page, a
			// malformed body) judged nothing: the save proceeds and says so (gh728).
			if msg, refuse := ops.ServedRefusal(listing, value, f["model_map"], name); refuse {
				l.err(msg)
				if ui.Confirm("save '"+value+"' anyway?") != 0 {
					return "", false
				}
			} else if ops.ServedByListing(listing, value, f["model_map"]) == ops.ServedUnknown {
				unchecked = shown + " answered without a usable model listing, so the model was not checked"
			}
		}
	}
	return unchecked, true
}

func (ed settingEditor) printSettingSaved(name, key, value, unchecked string, clearBudget bool) {
	l := ed.env
	// stdout carries the value alone on its own line, for a script to capture.
	// On the terminal the Saved sentence goes to, that line is an echo: a full
	// terminal folds it into the sentence, as every picker folds its answer
	// (#361); a dumb one cannot erase, so there it is left out (#358).
	if clearBudget {
		if isTTY(2) {
			fmt.Fprintf(os.Stderr, "%sCleared%s %s %s %s(live)%s\n",
				l.colors.accent, l.colors.reset, name, key, l.colors.dim, l.colors.reset)
		}
		return
	}
	shared := sameTerminal(os.Stdout, os.Stderr)
	fold := shared && os.Getenv("TERM") != "dumb"
	if !shared || fold {
		fmt.Println(value)
	}
	if fold {
		_, columns := ui.TermSize()
		ui.EraseLines(valueRows(value, columns))
	}
	if isTTY(2) {
		when := "(new sessions)"
		if key == "monthly_budget_usd" {
			when = "(live)"
		}
		fmt.Fprintf(os.Stderr, "%sSaved%s %s %s = %s%s%s %s%s%s\n",
			l.colors.accent, l.colors.reset, name, key, l.colors.bold, value, l.colors.reset, l.colors.dim, when, l.colors.reset)
	}
	if unchecked != "" {
		// The save stands — custom ids stay allowed — but it says what nobody
		// could check, on the channel a person reads: stdout kept carrying the
		// value alone, for the script that captured it (gh728).
		say(name + ": saved unchecked — " + unchecked)
	}
}

// configEditor owns `ccmorph config` connection and defaults edits.
type configEditor struct{ env *runtimeEnv }

// config is `ccmorph config [profile]`: endpoint, credential and defaults in one
// save. A terminal chooses a section; piped input keeps the full sequence.
func (flow *configFlow) config(args []string) int {
	if len(args) > 1 {
		return (profileGuard{env: flow.env}).extraArg("config", args[1])
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	if !flow.requireProfile(&name, "config") {
		return 1
	}
	release, ok := (rmFlow{env: flow.env}).acquireLock(name)
	if !ok {
		return 1
	}
	defer release()
	// The conf's one validator runs before any store read: a profile `list`
	// would skip must not answer from the store with a different fault (GH-839).
	f, ok := flow.env.profiles.readRaw(name)
	if !ok {
		return 1
	}
	snapshot, rc := flow.env.profiles.configStore("snapshot", name, "")
	if rc != 0 {
		return 1
	}
	typ := f["type"]
	connection := configConnection{endpoint: f["base_url"], credential: f["api_key"]}
	if connection.credential == "" {
		connection.credential = f["token"]
	}
	model, rc := flow.env.profiles.configStore("get", name, "model")
	if rc != 0 {
		return 1
	}
	effort, rc := flow.env.profiles.configStore("get", name, "effort")
	if rc != 0 {
		return 1
	}
	ed := configEditor{env: flow.env}
	if !ed.editConfigConnection(name, typ, f, &connection) {
		return 1
	}
	if err := profile.Validate(name, f); err != nil {
		flow.env.err(err.Error())
		return 1
	}
	return ed.saveProfileConfig(name, typ, model, effort, snapshot, connection)
}

func (ed configEditor) saveProfileConfig(name, typ, model, effort, snapshot string, connection configConnection) int {
	l := ed.env
	section, endpoint, credential := connection.section, connection.endpoint, connection.credential
	var ok bool
	// Only a model the person answered, even the same id, is saved as theirs:
	// keeping it (Enter, the Keep row, or a connection-only edit) leaves an
	// imported model's model_source marker in place (#862).
	modelKept := true
	if section != "connection" {
		preview := []string{endpoint, credential}
		if model, modelKept, ok = (&configFlow{env: l}).promptDefault("model", name, model, typ, endpoint, preview); !ok {
			(&configFlow{env: l}).configInputEnded()
			return 1
		}
		if effort, _, ok = (&configFlow{env: l}).promptDefault("effort", name, effort, typ, endpoint, preview); !ok {
			(&configFlow{env: l}).configInputEnded()
			return 1
		}
	}
	say("Profile: " + name)
	if section != "defaults" {
		if typ == "apikey" {
			shown, _ := gatewayd.NativeBase(endpoint)
			say("Endpoint: " + shownEndpoint(shown))
		}
		say("Credential: hidden")
	}
	say("Model: " + ui.ValueOrUnsaved(model, "model", ops.Maskable(typ, endpoint)) + " · Effort: " + ui.ValueOrUnsaved(effort, "effort", ops.Maskable(typ, endpoint)))
	save := l.profiles.storeArgs("configure", name, "")
	change := store.StoreChange{Effort: effort, Snapshot: snapshot, Type: typ, Endpoint: endpoint, Credential: credential, KeepCredential: !connection.credentialChanged}
	if !modelKept {
		change.Model = model
	}
	save.Change = change
	if _, rc := l.profiles.runStore(save, os.Stderr); rc != 0 {
		return 1
	}
	fmt.Println("Saved " + name + " (new sessions)")
	return 0
}

type configConnection struct {
	section, endpoint, credential string
	credentialChanged             bool
}

func (ed configEditor) editConfigConnection(name, typ string, f map[string]string, connection *configConnection) bool {
	section := "all"
	if isTTY(0) {
		section = "defaults"
		if typ == "apikey" || typ == "token" {
			rows := "defaults\tModel and effort\tDefaults for new sessions"
			if typ == "apikey" {
				rows += "\nconnection\tConnection\tEndpoint or API key"
			} else {
				rows += "\nconnection\tSign-in token\tReplace the stored token"
			}
			s, rc := ui.Select("native", "Settings — "+name, rows, "", ops.FzfInstallStep)
			if rc != 0 {
				return false
			}
			section = s
		}
	}
	connection.section = section
	var ok bool
	if section != "defaults" && typ == "apikey" {
		connection.endpoint, ok = ed.configureEndpoint(name, connection.endpoint, f)
		if !ok {
			return false
		}
	}
	if section != "defaults" && (typ == "apikey" || typ == "token") {
		connection.credential, connection.credentialChanged, ok = ed.configureCredential(section, typ, connection.credential, f)
		if !ok {
			return false
		}
	}
	return true
}

func (ed configEditor) configureEndpoint(name, endpoint string, f map[string]string) (string, bool) {
	l := ed.env
	shown, _ := gatewayd.NativeBase(endpoint)
	// The keep-current echo is a rendering, not the stored value: the
	// masked line is shown and the answered line folds to a masked
	// receipt, while an empty answer keeps the saved value verbatim
	// (GH-1038).
	answer, ok := (&configFlow{env: l}).configAskShown("Endpoint ["+shownEndpoint(shown)+"]: ", shownEndpoint)
	if !ok {
		return "", false
	}
	if answer != "" {
		endpoint = answer
	}
	f["base_url"] = endpoint
	if endpoint != "" {
		if err := profile.ValidateBaseURL("profile '"+name+"'", endpoint); err != nil {
			l.err(err.Error())
			return "", false
		}
	}
	return endpoint, true
}

func (ed configEditor) configureCredential(section, typ, credential string, f map[string]string) (string, bool, bool) {
	l := ed.env
	credentialChanged := false
	replace := section == "connection"
	if !replace {
		yes, ok := (&configFlow{env: l}).configConfirm("Replace stored credential?")
		if !ok {
			return "", false, false
		}
		replace = yes
	}
	if replace {
		answer, ok := (&configFlow{env: l}).configAsk("Credential (hidden; Enter keeps current): ", true)
		if !ok {
			return "", false, false
		}
		if answer != "" && answer != credential {
			credential = answer
			credentialChanged = true
		}
	}
	if strings.ContainsAny(credential, "\r\n") {
		l.err("credential contains CR/LF")
		return "", false, false
	}
	if typ == "apikey" {
		f["api_key"] = credential
	} else {
		f["token"] = credential
	}
	return credential, credentialChanged, true
}
