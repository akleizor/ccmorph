package cli

import (
	"fmt"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/akleizor/ccmorph/profile"
)

// profileDesc is one profile as every surface that describes it shows it: the
// name, the kind label, the detail under the kind, and the two marks — private
// (#292) and the default. `list` and the profile menu render the same desc,
// each in its own theme (#489).
type profileDesc struct {
	name            string
	typ             string
	kind, detail    string
	private, active bool
}

// describeProfiles is the one walk that describes every profile: enumeration,
// the skip wording for an invalid one, the type switch that builds the kind and
// its detail, and the marks. Both engines that describe profiles — `list` and
// the profile menu — render from it, so a fact settles here once and shows
// wherever a profile is described (#489: the private mark had reached `list`
// only, the Browser login fallback the menu only). accept, when set, is the
// chooser's own filter over a profile's fields: it decides which profiles a
// command can answer with, not how they are described (GH-790). The count is
// the profiles skipped as invalid, so the caller can keep "No profiles yet" for
// a home that really holds none (GH-839).
func (l *launcher) describeProfiles(active string, types []string, accept func(map[string]string) bool) ([]profileDesc, int) {
	var descs []profileDesc
	skipped := 0
	for _, n := range l.confNames() {
		f, err := l.readProfile(n, func(line string) { fmt.Fprintln(os.Stderr, line) })
		if err != nil {
			// The fault line names what the skip line does not — but only for
			// a content fault: a name the validator itself rejects is fully
			// told by the skip line, and the bare refusal under it was a
			// second, redundant answer (GH-915).
			if profile.ValidName(n) {
				l.err(err.Error())
			}
			say(l.skipNotice(n, err))
			skipped++
			continue
		}
		typ := f["type"]
		if len(types) > 0 && !slices.Contains(types, typ) {
			continue
		}
		if accept != nil && !accept(f) {
			continue
		}
		d := profileDesc{name: n, typ: typ, kind: profile.KindLabel(typ, f["provider"])}
		switch typ {
		case "sub":
			d.detail = f["email"]
		case "provider":
			// No saved model yet: the sign-in is the browser login `add`
			// performed, and that is the detail worth showing.
			d.detail = l.accountModel(n)
			if d.detail == "" {
				d.detail = "Browser login"
			} else {
				d.detail += ", " + l.modelOrigin(n) // #862
			}
		case "apikey":
			// Shown through the one masking rule (GH-1038): a password in
			// the URL never rides the detail every surface prints, and a
			// blank endpoint reads as the default it means.
			d.detail = shownEndpoint(f["base_url"])
			if m := l.accountModel(n); m != "" {
				d.detail += " → " + m + ", " + l.modelOrigin(n)
			}
		}
		d.private = f["private"] == "1"
		d.active = n == active
		descs = append(descs, d)
	}
	return descs, skipped
}

// skipNotice is the one line a listing says for a conf it cannot read: the
// name it skipped and the repair that would load it again (GH-839). quota
// says it too, so no verb drops a configured profile from its report in
// silence (GH-915). The sentence is util.SkipNotice's, spelled once for every
// reader that names a refused conf — cli listings, quota, the router's notes
// and its hook's stderr (GH-1138); the "ccmorph: " prefix stays this surface's.
func (l *launcher) skipNotice(n string, err error) string {
	return "ccmorph: " + util.SkipNotice(n, l.repair(n, err))
}

// repair is profile.Repair, except for a stem with no private state of its
// own: an rm of the empty stem is a usage fault, not a removal, and
// `ccmorph rm .` would name the profiles directory — so the removal there is
// the one conf file, spelled for the shell with its path and after `--`, so a
// relative state root that starts with `-` is read as the file it names, not
// as an option (GH-915).
func (l *launcher) repair(n string, err error) string {
	if profile.OwnStateName(n) {
		return profile.Repair(err, n)
	}
	return "fix " + n + ".conf, or delete that file: rm -- " + profile.ShellWord(filepath.Join(l.dir, n+".conf"))
}

// profileRows is _ccm_profile_rows: ID<TAB>kind<TAB>detail<TAB>marker per
// profile, rendered from the one description walk (#489). accept, when set,
// is the chooser's filter over the profile's fields (GH-790).
func (l *launcher) profileRows(active string, types []string, accept func(map[string]string) bool) []string {
	var rows []string
	descs, _ := l.describeProfiles(active, types, accept)
	for _, d := range descs {
		detail := d.detail
		if d.private {
			// The mark #292 put on `list`, in the menu's single grey detail
			// column: the menu has one theme and no per-kind colours, so the
			// mark rides beside the other facts instead of `list`'s yellow.
			if detail == "" {
				detail = "· private"
			} else {
				detail += " · private"
			}
		}
		marker := ""
		if d.active {
			marker = "default"
		}
		rows = append(rows, d.name+"\t"+d.kind+"\t"+strings.ReplaceAll(detail, "\t", " ")+"\t"+marker)
	}
	return rows
}

// menuProfile is _ccm_menu_profile: the profile chooser, limited to types when given.
func (l *launcher) menuProfile(types ...string) (string, bool) {
	rows := l.profileRows(l.active(), types, nil)
	if len(rows) == 0 {
		switch {
		case len(l.confNames()) == 0:
			l.err(noProfilesMsg)
		case len(types) > 0:
			l.err("no compatible profiles for this command. Run: ccmorph add <profile>")
		default:
			l.err("no saved profiles. Run: ccmorph add <profile>")
		}
		return "", false
	}
	v, rc := uiSelect("search", "Profile", strings.Join(rows, "\n"), "all")
	return v, rc == 0 && v != ""
}

// hasStoredCredential is the credential picker's filter: credOf is what `cred`
// prints, so a profile passes the chooser only when that command could answer
// with it (GH-790).
func hasStoredCredential(f map[string]string) bool { return credOf(f) != "" }

// menuProfileCred is the credential chooser: of the kinds that can carry a
// credential, it offers only the profiles that actually store one, as the
// help promises — a keyless profile in the list is a choice that can only fail
// after it is made (GH-790). When none qualifies, the answer names a way that
// can actually add a credential instead of opening an empty menu: `config`
// writes a key or token onto a profile of a kind that carries one, while a
// kind that stores none at all (a Claude account signs in through the browser)
// has no credential section there, so only a new profile can be the answer.
func (l *launcher) menuProfileCred() (string, bool) {
	rows := l.profileRows(l.active(), []string{"apikey", "token"}, hasStoredCredential)
	if len(rows) == 0 {
		switch {
		case len(l.confNames()) == 0:
			l.err(noProfilesMsg)
		case len(l.profileRows(l.active(), []string{"apikey", "token"}, nil)) > 0:
			l.err("no profile has a stored key or token. Add one: ccmorph config <profile>")
		default:
			l.err("no compatible profiles for this command. Run: ccmorph add <profile>")
		}
		return "", false
	}
	v, rc := uiSelect("search", "Profile", strings.Join(rows, "\n"), "all")
	return v, rc == 0 && v != ""
}

// modelRows is the picker's text for gateway models: one
// "<id>\t<owner or display name>" per line.
func modelRows(rows []util.ModelRow) string {
	lines := make([]string, len(rows))
	for i, r := range rows {
		lines[i] = r.ID + "\t" + r.Label
	}
	return strings.Join(lines, "\n")
}

// nativeAliases is the picker's rows for a subscription route's native tiers:
// one "<word>\tClaude Code <Word> alias" per tier word, in the list's order.
// Built from modelid.TierWords, so the picker cannot offer a word the store does
// not resolve and cannot miss one it does (#539).
func nativeAliases() string {
	rows := make([]string, len(modelid.TierWords))
	for i, w := range modelid.TierWords {
		rows[i] = w + "\tClaude Code " + title(w) + " alias"
	}
	return strings.Join(rows, "\n")
}

// effortRows mirrors profile.Efforts, lowest to highest, one "<level>\t<description>"
// per line (#264).
const effortRows = "low\tFastest, least thorough\nmedium\tBalanced\nhigh\tMore reasoning\nxhigh\tEven more reasoning\nmax\tMost reasoning, slowest"

// valueRows is _ccm_value_rows. base and key, when set, preview an unsaved endpoint.
func (l *launcher) valueRows(slot, name string, preview ...string) (string, bool) {
	switch slot {
	case "model":
		f, ok := l.readRaw(name)
		if !ok {
			return "", false
		}
		switch f["type"] {
		case "apikey":
			listing, ok := l.modelsJSON(name, preview...)
			if !ok {
				return "", false
			}
			rows, ok := util.GwModels(l.conf(name), true, listing)
			if !ok {
				// The exclusions, not the endpoint, are what removed every model;
				// say so and name the list to shorten (#862).
				if util.ExclusionsLeaveNone(l.conf(name), listing) {
					l.err(util.ExclusionsRefusal(name, l.conf(name)))
				} else {
					l.err(util.NoUsableModel(name))
				}
				return "", false
			}
			return modelRows(rows), true
		case "sub", "token":
			return nativeAliases(), true
		case "provider":
			var rows []string
			for _, v := range util.SavedProviderModels(filepath.Join(l.profileDirs, name, ".claude.json")) {
				rows = append(rows, v+"\tSaved provider model")
			}
			return strings.Join(rows, "\n"), true
		}
		return "", true
	case "effort":
		return effortRows, true
	}
	l.err("no picker for '" + slot + "'")
	return "", false
}

// effortLabel is the picker's label for one effort level: the plain name,
// naming beside it the value the commands accept (#367).
func effortLabel(value string) string {
	label := strings.ToUpper(value[:1]) + strings.ToLower(value[1:])
	if value == "xhigh" {
		label = "Extra high (xhigh)"
	}
	return label
}

// effortLabeled is the effort menu's shared construction: every level keeps
// its value, gains its label, and keeps the detail its row carried (#367).
// The Back-enabled wizard walk builds its menu here too, so the menu a person
// steps back into is the one they left (#1245).
func effortLabeled(rows, display string) []string {
	var labeled []string
	for _, row := range splitRows(rows) {
		value := rowID(row)
		if !strings.HasPrefix(value, "@") {
			detail := strings.TrimPrefix(row, value+"\t")
			if display == "labels" {
				if _, d, ok := strings.Cut(detail, "\t"); ok {
					detail = d
				}
			}
			row = value + "\t" + effortLabel(value) + "\t" + detail
		}
		labeled = append(labeled, row)
	}
	return labeled
}

// chooseValue is _ccm_choose_value: effort is a fixed menu, models are searchable.
func chooseValue(slot, prompt, rows, display string) (string, int) {
	return chooseValueBack(slot, prompt, rows, display, false)
}

// chooseValueBack is chooseValue under one per-call Esc policy: escBack true
// is a wizard child's menu, where a bare Esc answers uiBack and every other
// leave keeps its contract (#1245).
func chooseValueBack(slot, prompt, rows, display string, escBack bool) (string, int) {
	if slot != "effort" {
		return uiSelectBack(escBack, "search", prompt, rows, display)
	}
	return uiSelectBack(escBack, "native", prompt, strings.Join(effortLabeled(rows, display), "\n"), "labels")
}

func title(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// pickValue is _ccm_pick_value: choose a model or effort for a saved profile.
func (l *launcher) pickValue(slot, name string) (string, bool) {
	return l.pickRows(slot, name, "", "all", func(rows string) (string, string) {
		return title(slot) + " — " + name, rows
	})
}

// pickLaunchModel is the model picker of `run -i`: the saved model first, as
// the Keep row `set model -i` opens on, so Enter alone means the saved model
// (#377). The custom-ID escape stays with the commands that can save one; a
// profile with nothing saved opens the plain catalogue, titled so.
// unserved, when set, is a saved model the gateway cannot serve: the heading names it.
func (l *launcher) pickLaunchModel(name, saved, unserved string) (string, bool) {
	heading := "Model — " + name
	switch {
	case unserved != "":
		heading += " (" + unserved + " is not served here)"
	case saved == "":
		heading += " (none saved)"
	}
	return l.pickRows("model", name, saved, "labels", func(rows string) (string, string) {
		return heading, strings.Join(menuRows("model", saved, "", "", rows, saved != "", false), "\n")
	})
}

// pickRows is the walk the two catalogue pickers share: read the slot's rows,
// refuse an empty catalogue with the one sentence, open the menu the caller
// builds from those rows, and answer a leave once. keep is what the menu's
// @keep row stands for; an empty keep means no such row was offered, so a
// catalogue value literally spelled @keep stays the answer.
func (l *launcher) pickRows(slot, name, keep, display string, menu func(rows string) (string, string)) (string, bool) {
	rows, ok := l.valueRows(slot, name)
	if !ok {
		return "", false
	}
	if rows == "" {
		l.err("No saved model list. Use: ccmorph config " + name + " to enter a custom ID.")
		return "", false
	}
	heading, list := menu(rows)
	choice, rc := chooseValue(slot, heading, list, display)
	if rc != 0 {
		// A leave is answered by the picker's own Cancelled line; the usage
		// line belongs to the headless refusal, where no picker ever ran and
		// the caller needs the direct command spelled out.
		if rc == 2 {
			say("Use: ccmorph set " + name + " " + slot + " <" + slot + ">")
		}
		return "", false
	}
	if choice == "@keep" && keep != "" {
		return keep, true
	}
	return choice, choice != ""
}

// defaultRows is the catalogue a default picker opens on, saying so when a
// model list cannot be read. base and key, when set, preview an unsaved endpoint.
func (l *launcher) defaultRows(slot, name, typ string, preview ...string) string {
	if slot == "model" && typ == "apikey" {
		say("Loading models from the selected endpoint…")
	}
	rows, _ := l.valueRows(slot, name, preview...)
	if slot == "model" && rows == "" {
		say("Model list unavailable. Keep the current default or enter a custom model ID.")
	}
	return rows
}

// menuRows is the list every model menu opens on: the current value first, as
// the Keep row, then the catalogue without it. keep offers that row even when
// nothing is set, as config can keep the unsaved state — worded as what
// keeping it means at launch (#381); custom adds the custom-ID escape, which
// belongs to the commands that can save one.
func menuRows(slot, current, typ, base, rows string, keep, custom bool) []string {
	menu := []string{}
	if keep {
		shown := current
		if shown == "" {
			shown = unsavedLabel(slot, typ, base)
		}
		menu = append(menu, "@keep\tKeep "+shown)
	}
	for _, row := range splitRows(rows) {
		value := rowID(row)
		if value == current {
			continue
		}
		menu = append(menu, value+"\t"+value+"\t"+strings.TrimPrefix(row, value+"\t"))
	}
	if custom && slot == "model" {
		menu = append(menu, "@custom\tEnter a custom model ID…")
	}
	return menu
}

// valueMenu is the menu every default picker opens: the current value first,
// the catalogue without it, and a custom-ID escape for models. keep offers the
// keep row even when nothing is set, as config can keep the unsaved state —
// worded as what keeping it means at launch (#381).
// kept is true when the answer keeps current — the Keep row, or Enter at the
// custom-ID prompt — rather than naming a value (#862).
func (l *launcher) valueMenu(slot, name, current, typ, base, rows string, keep bool) (value string, kept, ok bool) {
	menu := menuRows(slot, current, typ, base, rows, keep, true)
	choice, rc := chooseValue(slot, "Default "+slot+" — "+name, strings.Join(menu, "\n"), "labels")
	if rc != 0 {
		return "", false, false
	}
	switch choice {
	case "@keep":
		return current, true, true
	case "@custom":
		answer, rc := uiInput("Custom model ID (Enter keeps current): ", false)
		if rc != 0 {
			return "", false, false
		}
		if answer == "" {
			return current, true, true
		}
		return answer, false, true
	}
	return choice, false, true
}

// pickModelDefault is the picker of `set <profile> model`: the same list, opened
// the same way, as the model step of config, with the saved model marked as the
// row to keep (#279).
func (l *launcher) pickModelDefault(name string) (string, bool) {
	f, ok := l.readRaw(name)
	if !ok {
		return "", false
	}
	current := l.accountModel(name)
	// A leave is answered by the picker's own Cancelled line (#280): no usage line here.
	v, _, ok := l.valueMenu("model", name, current, f["type"], f["base_url"], l.defaultRows("model", name, f["type"]), current != "")
	return v, ok
}

func say(msg string) { fmt.Fprintln(os.Stderr, msg) }
