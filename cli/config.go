package cli

import (
	"encoding/json"
	"fmt"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"os"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/profile"
)

func interactive(a string) bool { return a == "-i" || a == "--interactive" }

// sameTerminal reports whether a and b are one terminal: the screen a person
// reads both on.
func sameTerminal(a, b *os.File) bool {
	if !isTTY(int(a.Fd())) || !isTTY(int(b.Fd())) {
		return false
	}
	sa, errA := a.Stat()
	sb, errB := b.Stat()
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}

// valueRows is how many terminal rows a value line took, columns wide: a line
// that exactly fills a row does not wrap, and the newline moves on (#361).
func valueRows(value string, columns int) int {
	return (max(cells(value), 1)-1)/columns + 1
}

// settingWord reports whether word is the model or effort setting, the two the
// shorthand lets lead a command when the profile is left out (#788).
func settingWord(word string) bool {
	return word == "model" || word == "effort"
}

// explicitKey reports whether word is a key the command reads or writes right
// after the profile. A key there means the word before it is the profile, never
// the shorthand: `get model base_url` reads the endpoint of a profile named
// model, the explicit form this change must keep.
func explicitKey(verb, word string) bool {
	switch word {
	case "model", "effort":
		return true
	case "base_url", "api_key", "--json":
		return verb == "get"
	}
	return false
}

// jsonLast moves a get's leading --json behind the profile slot: the flag reads
// the same wherever it stands (#788). The word after it, if any, is the profile;
// "" when it was left out. moved reports a leading --json.
func jsonLast(args []string) (out []string, moved bool) {
	if len(args) == 0 || args[0] != "--json" {
		return args, false
	}
	name := ""
	if len(args) > 1 {
		name = args[1]
	}
	return []string{name, "--json"}, true
}

// getSet is `ccmorph get [profile] [model|effort|base_url|api_key|--json]` and `ccmorph set [profile]
// [model|effort] [value]`. A missing profile, key or value opens its chooser.
func (l *launcher) getSet(verb string, args []string) int {
	if verb == "get" && len(args) > 2 {
		return l.extraArg(verb, args[2])
	}
	if verb == "set" && len(args) > 3 {
		return l.extraArg(verb, args[3])
	}
	at := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	// --json is a flag wherever it stands, so a leading one moves behind the
	// profile slot before any word is read as a profile (#788).
	jsonFirst := false
	if verb == "get" {
		args, jsonFirst = jsonLast(args)
	}
	name := at(0)
	shorthand := settingWord(name) && !explicitKey(verb, at(1))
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
		if names := l.confNames(); len(names) == 1 {
			name = names[0]
		}
	}
	if !l.requireProfile(&name, verb) {
		return 1
	}
	// The chooser's pick takes args[0]'s place whether the menu ran or not —
	// name is args[0] when it did not.
	args = append([]string{name}, args[min(1, len(args)):]...)
	key := at(1)
	pick := func(key string) (string, bool) {
		if key == "model" {
			return l.pickModelDefault(name)
		}
		return l.pickValue(key, name)
	}
	if verb == "set" && (key == "model" || key == "effort") && (len(args) == 2 || interactive(at(2))) {
		v, ok := pick(key)
		if !ok {
			return 1
		}
		if v == "" {
			// The picker kept a default that was never set: nothing to store.
			return 0
		}
		args = []string{name, key, v}
	}
	if (key == "" || interactive(key)) && len(args) <= 2 {
		k, rc := uiSelect("native", "Setting — "+name,
			"model\tModel\tDefault model for new sessions\neffort\tEffort\tDefault effort level", "")
		if rc != 0 {
			return 1
		}
		key = k
		args = []string{name, key}
		if verb == "set" {
			v, ok := pick(key)
			if !ok {
				return 1
			}
			if v == "" {
				// The picker kept a default that was never set: nothing to store.
				return 0
			}
			args = append(args, v)
		}
	}
	// get is the one public read of a profile, so scripts never parse its .conf;
	// --json adds the tier map ({alias: model}) a launch resolves.
	if verb == "get" && key == "api_key" {
		return l.cred([]string{name})
	}
	if verb == "get" && (key == "base_url" || key == "--json") {
		f, ok := l.readRaw(name)
		if !ok {
			return 1
		}
		if key == "--json" {
			out := map[string]any{"profile": name, "type": f["type"], "base_url": f["base_url"], "api_key": credOf(f)}
			out["model"], _ = l.configStoreQ("get", name, "model")
			out["effort"], _ = l.configStoreQ("get", name, "effort")
			// The tier map a launch serves, through resolveTier, so a caller that
			// pins tiers (the Remote Control supervisor) reads them here rather
			// than keeping a second copy that drifts.
			tiers := map[string]string{}
			for _, tier := range modelid.TierWords {
				if m, ok := resolveTier(tier,
					func(key string) (string, bool) { v, ok := f["env."+key]; return v, ok },
					func(tier string) (string, bool) { return l.tierAlias(name, tier) }); ok {
					tiers[tier] = m
				}
			}
			out["tiers"] = tiers
			b, _ := json.Marshal(out)
			fmt.Println(string(b))
			return 0
		}
		if f["base_url"] == "" {
			say(name + ": no base_url — it connects to the provider directly")
			return 0
		}
		fmt.Println(f["base_url"])
		return 0
	}
	if key != "model" && key != "effort" {
		if strings.EqualFold(key, "reasoning") {
			// The menus once called this setting reasoning (#367): say the word
			// the commands take, not a usage line whose [model|effort] buries it.
			l.err("the setting is called effort, not reasoning")
		}
		l.err("usage: " + usageLine(verb))
		return 2
	}
	if verb == "get" {
		if len(args) != 2 {
			l.err("usage: " + usageLine("get"))
			return 2
		}
		// The one conf validator every reader shares: a profile `list` would
		// skip must not answer confidently here (GH-839).
		if _, ok := l.readRaw(name); !ok {
			return 1
		}
		out, rc := l.configStore("get", name, key)
		if rc != 0 {
			return rc
		}
		if out == "" {
			// Unset is a real state, not a broken one (#268): say so on stderr
			// and keep stdout empty — not even a newline — for scripts. The
			// words after the dash are the shared unsaved-state words (#381):
			// what a launch of this profile does with nothing saved.
			if key == "model" {
				typ, base := "", ""
				if f, ok := l.readQuiet(name); ok {
					typ, base = f["type"], f["base_url"]
				}
				say(name + ": no model saved — " + unsavedModelWords(typ, base))
			} else {
				say(name + ": no effort saved — " + unsavedEffortWords)
			}
			return 0
		}
		fmt.Println(out)
		return 0
	}
	if len(args) != 3 || args[2] == "" {
		l.err("usage: " + usageLine("set"))
		return 2
	}
	if rc, done := l.locked(lockKey(name), append([]string{"set"}, args...)); done {
		return rc
	}
	value := args[2]
	// A set is judged on the conf it will leave behind: overwriting the one
	// value the file refuses is the repair, and every other refusal still
	// stands (GH-839).
	if _, err := l.readProfile(name, func(line string) { fmt.Fprintln(os.Stderr, line) }); err != nil {
		if key != "effort" || !slices.Contains(profile.Efforts, value) {
			l.err(err.Error())
			return 1
		}
		if _, rerr := profile.ReadForSave(l.dir, name, true, profile.Defaults(), func(string) {}, map[string]string{key: value}); rerr != nil {
			l.err(rerr.Error())
			return 1
		}
	}
	// unchecked is a save no listing vouched for, in the sentence that says so
	// after the save stands; empty when the save was checked or none was asked
	// for (the saved model kept, a native route, no key to ask with).
	unchecked := ""
	if key == "model" {
		// A gateway that answers its listing knows what it serves: an id it does
		// not serve is saved only when the person confirms it, because the
		// alternative is a session that fails at its first message (#267). A
		// listing that cannot be read adjudicates nothing, so the save proceeds —
		// but says it went unchecked, the way the add says a key it could not ask
		// about was not checked (gh728). The model already saved is not judged
		// again: keeping it changes nothing (#279).
		if f, ok := l.read(name); ok && value != l.accountModel(name) && f["type"] == "apikey" && !util.NativeBase(f["base_url"]) && strings.TrimSpace(f["api_key"]) != "" {
			listing, status, answered := util.ListingReply(f["base_url"], f["api_key"])
			shown := profile.RedactURL(f["base_url"])
			switch {
			case !answered:
				unchecked = shown + " did not answer, so the model was not checked"
			case status != 0:
				unchecked = fmt.Sprintf("%s answered HTTP %d, so the model was not checked", shown, status)
			default:
				// An answer that is no listing (an empty 204, {}, a page, a
				// malformed body) judged nothing: the save proceeds and says so (gh728).
				if msg, refuse := util.ServedRefusal(listing, value, f["model_map"], name); refuse {
					l.err(msg)
					if uiConfirm("save '"+value+"' anyway?") != 0 {
						return 1
					}
				} else if util.ServedByListing(listing, value, f["model_map"]) == util.ServedUnknown {
					unchecked = shown + " answered without a usable model listing, so the model was not checked"
				}
			}
		}
	}
	model, effort := "", ""
	if key == "model" {
		model = value
	} else {
		effort = value
	}
	set := l.storeArgs("set", name, "")
	set.Change = util.StoreChange{Model: model, Effort: effort}
	if _, rc := l.runStore(set, os.Stderr); rc != 0 {
		return 1
	}
	// stdout carries the value alone on its own line, for a script to capture.
	// On the terminal the Saved sentence goes to, that line is an echo: a full
	// terminal folds it into the sentence, as every picker folds its answer
	// (#361); a dumb one cannot erase, so there it is left out (#358).
	shared := sameTerminal(os.Stdout, os.Stderr)
	fold := shared && os.Getenv("TERM") != "dumb"
	if !shared || fold {
		fmt.Println(value)
	}
	if fold {
		_, columns := termSize()
		eraseLines(valueRows(value, columns))
	}
	if isTTY(2) {
		fmt.Fprintf(os.Stderr, "%sSaved%s %s %s = %s%s%s %s(new sessions)%s\n",
			l.accent, l.reset, name, key, l.bold, value, l.reset, l.dim, l.reset)
	}
	if unchecked != "" {
		// The save stands — custom ids stay allowed — but it says what nobody
		// could check, on the channel a person reads: stdout kept carrying the
		// value alone, for the script that captured it (gh728).
		say(name + ": saved unchecked — " + unchecked)
	}
	return 0
}

// config is `ccmorph config [profile]`: endpoint, credential and defaults in one
// save. A terminal chooses a section; piped input keeps the full sequence.
func (l *launcher) config(args []string) int {
	if len(args) > 1 {
		return l.extraArg("config", args[1])
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	if !l.requireProfile(&name, "config") {
		return 1
	}
	if rc, done := l.locked(lockKey(name), []string{"config", name}); done {
		return rc
	}
	// The conf's one validator runs before any store read: a profile `list`
	// would skip must not answer from the store with a different fault (GH-839).
	f, ok := l.readRaw(name)
	if !ok {
		return 1
	}
	snapshot, rc := l.configStore("snapshot", name, "")
	if rc != 0 {
		return 1
	}
	typ, endpoint := f["type"], f["base_url"]
	credential := f["api_key"]
	if credential == "" {
		credential = f["token"]
	}
	model, rc := l.configStore("get", name, "model")
	if rc != 0 {
		return 1
	}
	effort, rc := l.configStore("get", name, "effort")
	if rc != 0 {
		return 1
	}
	section := "all"
	// Only a model the person answered, even the same id, is saved as theirs:
	// keeping it (Enter, the menu's Keep row, or a connection-only edit) leaves
	// an imported model's model_source marker in place (#862).
	modelKept := true
	credentialChanged := false
	if isTTY(0) {
		// A terminal walks the wizard screen by screen: a bare Esc on any
		// screen after the first steps back one screen, keeping every answer
		// confirmed since (#1245).
		var rc int
		if section, rc = l.configWizard(name, typ, &model, &effort, &modelKept, &endpoint, &credential, &credentialChanged); rc != 0 {
			return rc
		}
		if section == "connection" {
			// The walk finished its own prompts and validated them on the way;
			// only a finished connection reaches the conf's fields, and only
			// the fields that section owns — a token edit never names base_url
			// (#1245, GH-1038's ownership).
			if typ == "apikey" {
				f["base_url"] = endpoint
				f["api_key"] = credential
			} else {
				f["token"] = credential
			}
		}
	}
	if !isTTY(0) && typ == "apikey" {
		shown, _ := nativeBase(endpoint)
		// The keep-current echo is a rendering, not the stored value: the
		// masked line is shown and the answered line folds to a masked
		// receipt, while an empty answer keeps the saved value verbatim
		// (GH-1038).
		answer, ok := l.configAskShown("Endpoint ["+shownEndpoint(shown)+"]: ", shownEndpoint)
		if !ok {
			return 1
		}
		if answer != "" {
			endpoint = answer
		}
		f["base_url"] = endpoint
		if endpoint != "" {
			if err := profile.ValidateBaseURL("profile '"+name+"'", endpoint); err != nil {
				l.err(err.Error())
				return 1
			}
		}
	}
	if !isTTY(0) && (typ == "apikey" || typ == "token") {
		// A terminal finished its connection inside the wizard; piped input is
		// the existing sequence, whose section is never "connection".
		replace := section == "connection"
		if !replace {
			yes, ok := l.configConfirm("Replace stored credential?")
			if !ok {
				return 1
			}
			replace = yes
		}
		if replace {
			answer, ok := l.configAsk("Credential (hidden; Enter keeps current): ", true)
			if !ok {
				return 1
			}
			if answer != "" && answer != credential {
				credential = answer
				credentialChanged = true
			}
		}
		if strings.ContainsAny(credential, "\r\n") {
			l.err("credential contains CR/LF")
			return 1
		}
		if typ == "apikey" {
			f["api_key"] = credential
		} else {
			f["token"] = credential
		}
	}
	if err := profile.Validate(name, f); err != nil {
		l.err(err.Error())
		return 1
	}
	if section != "connection" && !isTTY(0) {
		// A terminal answered these two screens in the wizard above; piped
		// input still answers the full sequence, one line per prompt (#971).
		preview := []string{endpoint, credential}
		if model, modelKept, ok = l.promptDefault("model", name, model, typ, endpoint, preview); !ok {
			l.configInputEnded()
			return 1
		}
		if effort, _, ok = l.promptDefault("effort", name, effort, typ, endpoint, preview); !ok {
			l.configInputEnded()
			return 1
		}
	}
	say("Profile: " + name)
	if section != "defaults" {
		if typ == "apikey" {
			shown, _ := nativeBase(endpoint)
			say("Endpoint: " + shownEndpoint(shown))
		}
		say("Credential: hidden")
	}
	say("Model: " + valueOrUnsaved(model, "model", typ, endpoint) + " · Effort: " + valueOrUnsaved(effort, "effort", typ, endpoint))
	save := l.storeArgs("configure", name, "")
	change := util.StoreChange{Effort: effort, Snapshot: snapshot, Type: typ, Endpoint: endpoint, Credential: credential, KeepCredential: !credentialChanged}
	if !modelKept {
		change.Model = model
	}
	save.Change = change
	if _, rc := l.runStore(save, os.Stderr); rc != 0 {
		return 1
	}
	fmt.Println("Saved " + name + " (new sessions)")
	return 0
}

// configScreen is one screen of `config`'s terminal walk. The stack of them is
// the walk: the screen below this one is where a bare Esc lands, so effort's
// Esc reopens the list — or the custom-ID prompt — that supplied the answer,
// the credential's Esc reopens the endpoint that supplied its URL, and only
// the root's Esc is the cancellation (#1245).
type configScreen int

const (
	configSettings configScreen = iota
	configModel
	configCustom
	configEffort
	configEndpoint
	configCredential
)

// configWizard walks `config`'s screens one at a time so a bare Esc on any
// screen after the first steps back exactly one screen instead of throwing
// away every answer confirmed since (#1245). Answers are drafts here: a
// reopened screen offers the draft as its Keep row, names it in its prompt or
// masks it as the URL its Enter keeps; text abandoned mid-word never reaches
// a draft, and drafts reach the store only when a section finishes — a root
// Esc, and any child's q, Ctrl+C, Ctrl+D or closed terminal, ends the run
// with that screen's own word and saves nothing. A screen runs the Back
// policy only while it is not the root: a profile with no Settings opens on
// the model list, and there Esc stays the cancellation every other picker
// keeps. The two sections keep their old boundaries: the defaults walk never
// asks for a URL or credential, and the connection walk — Settings to
// endpoint to credential, or straight to the sign-in token — never opens the
// model list, so a draft from one never reaches the other's save.
//
// It returns the section that finished — "defaults" or "connection" — and rc 1
// for a leave. model, effort, modelKept, endpoint, credential and
// credentialChanged carry a finished section's answers out; a leave writes
// through nothing.
func (l *launcher) configWizard(name, typ string, model, effort *string, modelKept *bool, endpoint, credential *string, credentialChanged *bool) (string, int) {
	stack := []configScreen{configModel}
	if typ == "apikey" || typ == "token" {
		stack[0] = configSettings
	}
	draftModel, draftEffort, kept := *model, *effort, true
	draftEndpoint, draftCredential, credChanged := *endpoint, *credential, false
	// The model screens query what is stored, never a connection draft: a
	// walk that abandoned a URL still lists models with the saved endpoint
	// and key (#1245).
	storedEndpoint, storedCredential := *endpoint, *credential
	customSeen := false
	for {
		child := len(stack) > 1
		switch stack[len(stack)-1] {
		case configSettings:
			rows := "defaults\tModel and effort\tDefaults for new sessions"
			if typ == "apikey" {
				rows += "\nconnection\tConnection\tEndpoint or API key"
			} else {
				rows += "\nconnection\tSign-in token\tReplace the stored token"
			}
			s, rc := uiSelect("native", "Settings — "+name, rows, "")
			if rc != 0 {
				return "", 1
			}
			if s == "connection" {
				// The token profile's connection is its sign-in token alone,
				// walked straight from Settings; an API key walks endpoint
				// first (#1245).
				if typ == "apikey" {
					stack = append(stack, configEndpoint)
				} else {
					stack = append(stack, configCredential)
				}
				continue
			}
			stack = append(stack, configModel)
		case configModel:
			rows := l.defaultRows("model", name, typ, storedEndpoint, storedCredential)
			menu := strings.Join(menuRows("model", draftModel, typ, storedEndpoint, rows, true, true), "\n")
			choice, rc := chooseValueBack("model", "Default model — "+name, menu, "labels", child)
			if rc == uiBack {
				stack = stack[:len(stack)-1]
				continue
			}
			if rc != 0 {
				return "", 1
			}
			switch choice {
			case "@custom":
				stack = append(stack, configCustom)
			case "@keep":
				// The draft already is the current value: keeping it says so
				// without touching it, or the import marker (#862).
				stack = append(stack, configEffort)
			default:
				// An answered id is the person's own, even the id that was
				// already there (#862).
				draftModel, kept = choice, false
				stack = append(stack, configEffort)
			}
		case configCustom:
			// A screen walked back into names the draft it holds, so Enter
			// keeps exactly the answer the Esc preserved; text abandoned
			// mid-word stays off the draft.
			prompt := "Custom model ID (Enter keeps current): "
			if customSeen {
				shown := draftModel
				if shown == "" {
					shown = unsavedLabel("model", typ, storedEndpoint)
				}
				prompt = "Custom model ID [" + shown + "] (Enter keeps current): "
			}
			customSeen = true
			answer, rc := uiInputBack(prompt, false)
			if rc == uiBack {
				stack = stack[:len(stack)-1]
				continue
			}
			if rc != 0 {
				return "", 1
			}
			if answer != "" {
				draftModel, kept = answer, false
			}
			stack = append(stack, configEffort)
		case configEffort:
			rows := l.defaultRows("effort", name, typ, storedEndpoint, storedCredential)
			menu := strings.Join(menuRows("effort", draftEffort, typ, storedEndpoint, rows, true, false), "\n")
			choice, rc := chooseValueBack("effort", "Default effort — "+name, menu, "labels", child)
			if rc == uiBack {
				stack = stack[:len(stack)-1]
				continue
			}
			if rc != 0 {
				return "", 1
			}
			if choice != "@keep" {
				draftEffort = choice
			}
			*model, *effort, *modelKept = draftModel, draftEffort, kept
			return "defaults", 0
		case configEndpoint:
			// The URL's own masking renders both the prompt's current value
			// and the answer's receipt, so an abandoned or reopened draft is
			// shown the same way as a stored one (GH-1038); Enter keeps it.
			shown, _ := nativeBase(draftEndpoint)
			answer, rc := uiInputShownBack("Endpoint ["+shownEndpoint(shown)+"]: ", false, shownEndpoint)
			if rc == uiBack {
				stack = stack[:len(stack)-1]
				continue
			}
			if rc != 0 {
				return "", 1
			}
			if answer != "" {
				draftEndpoint = answer
			}
			if draftEndpoint != "" {
				if err := profile.ValidateBaseURL("profile '"+name+"'", draftEndpoint); err != nil {
					l.err(err.Error())
					return "", 1
				}
			}
			stack = append(stack, configCredential)
		case configCredential:
			// Hidden, like the forward path always was: Enter keeps the
			// stored value, a typed secret replaces it, and a Back discards
			// this screen's partial text without naming it (#1245).
			answer, rc := uiInputBack("Credential (hidden; Enter keeps current): ", true)
			if rc == uiBack {
				stack = stack[:len(stack)-1]
				continue
			}
			if rc != 0 {
				return "", 1
			}
			if answer != "" && answer != draftCredential {
				draftCredential = answer
				credChanged = true
			}
			if strings.ContainsAny(draftCredential, "\r\n") {
				l.err("credential contains CR/LF")
				return "", 1
			}
			*endpoint, *credential, *credentialChanged = draftEndpoint, draftCredential, credChanged
			return "connection", 0
		}
	}
}

// promptDefault is _ccm_prompt_default: keep the current value by default, and
// allow a custom model id when the catalogue is unavailable. Nothing saved
// shows as the none it keeps with the words for what that means at launch.
// kept is true when the answer keeps current (Enter, or the menu's keep) (#862).
func (l *launcher) promptDefault(slot, name, current, typ, base string, preview []string) (value string, kept, ok bool) {
	shown := current
	if shown == "" {
		shown = unsavedLabel(slot, typ, base)
	}
	if !isTTY(0) {
		answer, rc := uiInput("Default "+slot+" ["+shown+"]: ", false)
		if rc != 0 {
			return "", false, false
		}
		if answer == "" {
			return current, true, true
		}
		return answer, false, true
	}
	return l.valueMenu(slot, name, current, typ, base, l.defaultRows(slot, name, typ, preview...), true)
}

// configNeedsTerminal is the one sentence a config run ends with when its
// stdin closes before every prompt is answered (GH-971). The prompts are a
// sequence — an endpoint, a credential, a model, an effort — so a person who
// pipes fewer answers than there are questions gets the rest of the questions
// unanswered; the run then used to stop on a bare prompt with no word about
// why, leaving a shell that looked like it had hung and then exited.
const configNeedsTerminal = "config needs a terminal, or one answer per prompt on stdin; input ended, nothing saved"

// configInputEnded names the cause when no terminal will answer and stdin ran
// out. A terminal's own Esc is a cancel with its picker's line, never this.
func (l *launcher) configInputEnded() {
	if !isTTY(0) {
		l.err(configNeedsTerminal)
	}
}

// configAsk is one config prompt whose answer a stdin that ended cannot give.
// A hidden answer's prompt closes its own line; a visible one is closed by
// uiInput's EOF, so the message always stands alone under the question.
func (l *launcher) configAsk(prompt string, secret bool) (string, bool) {
	answer, rc := uiInput(prompt, secret)
	if rc != 0 {
		l.configInputEnded()
		return "", false
	}
	return answer, true
}

// configAskShown is configAsk with a display rule for the answered line: the
// receipt names the value through shown while the answer returned — and the
// value saved when the person just presses Enter — stays exactly what was
// typed (GH-1038).
func (l *launcher) configAskShown(prompt string, shown func(string) string) (string, bool) {
	answer, rc := uiInputShown(prompt, false, shown)
	if rc != 0 {
		l.configInputEnded()
		return "", false
	}
	return answer, true
}

// configConfirm asks a yes/no question the same way: an unanswered stdin is
// named, a terminal's cancel is not.
func (l *launcher) configConfirm(prompt string) (bool, bool) {
	switch uiConfirm(prompt) {
	case 0:
		return true, true
	case 1:
		return false, true
	}
	l.configInputEnded()
	return false, false
}
