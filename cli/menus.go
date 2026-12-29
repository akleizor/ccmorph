package cli

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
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

// Workers load uncached profiles without touching the launcher memo or emitting
// diagnostics. Callers replay diagnostics from the results in input order.
func (flow *configFlow) readProfilesParallel(names []string, keepWarnings bool) []confMemo {
	loaded := make([]*confMemo, len(names))
	var misses []int
	for i, name := range names {
		loaded[i] = flow.env.profiles.cache.confReads[name]
		if loaded[i] == nil {
			misses = append(misses, i)
		}
	}
	if len(misses) > 0 {
		const maxProfileReaders = 8
		jobs := make(chan int)
		var workers sync.WaitGroup
		for range min(len(misses), maxProfileReaders) {
			workers.Go(func() {
				for i := range jobs {
					loaded[i] = flow.env.profiles.loadProfile(names[i])
				}
			})
		}
		for _, i := range misses {
			jobs <- i
		}
		close(jobs)
		workers.Wait()
		for _, i := range misses {
			flow.env.profiles.memoProfile(names[i], loaded[i])
		}
	}
	results := make([]confMemo, len(names))
	for i, m := range loaded {
		results[i] = confMemo{fields: maps.Clone(m.fields), err: m.err}
		if keepWarnings {
			results[i].notices = m.notices
		}
	}
	return results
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
func (flow *configFlow) describeProfiles(active string, types []string, accept func(map[string]string) bool) ([]profileDesc, int) {
	var descs []profileDesc
	skipped := 0
	names := flow.env.profiles.confNames()
	for i, m := range flow.readProfilesParallel(names, true) {
		n, f, err := names[i], m.fields, m.err
		for _, line := range m.notices {
			say(line)
		}
		if err != nil {
			// The fault line names what the skip line does not — but only for
			// a content fault: a name the validator itself rejects is fully
			// told by the skip line, and the bare refusal under it was a
			// second, redundant answer (GH-915).
			if profile.ValidName(n) {
				flow.env.err(err.Error())
			}
			say(flow.skipNotice(n, err))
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
		flow.fillProfileDetail(&d, f)
		d.private = f["private"] == "1"
		d.active = n == active
		descs = append(descs, d)
	}
	return descs, skipped
}

func (flow *configFlow) fillProfileDetail(d *profileDesc, f map[string]string) {
	switch d.typ {
	case "sub":
		d.detail = f["email"]
	case "provider":
		// Name the bridge binary generically via BridgeDriver so any provider
		// with multiple bridge options (or any future CLI driver) reads clearly
		// in `list` and every profile picker.
		driver := bridge.BridgeDriverForIn(flow.env.dir, f["provider"])
		if driver.DisplayName != "" {
			d.kind = driver.DisplayName
		}
		d.detail = flow.env.profiles.accountModel(d.name)
		if d.detail == "" {
			if driver.VerifyLogin == nil {
				d.detail = "Browser login"
			} else {
				d.detail = "CLI login"
			}
		} else {
			d.detail += ", " + profileGuard{env: flow.env}.modelOrigin(d.name) // #862
		}
		d.detail += " · via " + driver.DisplayBinary()
	case "apikey":
		// Shown through the one masking rule (GH-1038): a password in
		// the URL never rides the detail every surface prints, and a
		// blank endpoint reads as the default it means.
		d.detail = shownEndpoint(f["base_url"])
		if m := flow.env.profiles.accountModel(d.name); m != "" {
			d.detail += " → " + m + ", " + profileGuard{env: flow.env}.modelOrigin(d.name)
		}
	}
}

// skipNotice is the one line a listing says for a conf it cannot read: the
// name it skipped and the repair that would load it again (GH-839). quota
// says it too, so no verb drops a configured profile from its report in
// silence (GH-915). The sentence is ops.SkipNotice's, spelled once for every
// reader that names a refused conf — cli listings, quota, the router's notes
// and its hook's stderr (GH-1138); the "ccmorph: " prefix stays this surface's.
func (flow *configFlow) skipNotice(n string, err error) string {
	return "ccmorph: " + ops.SkipNotice(n, flow.repair(n, err))
}

// repair is profile.Repair, except for a stem with no private state of its
// own: an rm of the empty stem is a usage fault, not a removal, and
// `ccmorph rm .` would name the profiles directory — so the removal there is
// the one conf file, spelled for the shell with its path and after `--`, so a
// relative state root that starts with `-` is read as the file it names, not
// as an option (GH-915).
func (flow *configFlow) repair(n string, err error) string {
	if profile.OwnStateName(n) {
		return profile.Repair(err, n)
	}
	return "fix " + n + ".conf, or delete that file: rm -- " + paths.ShellQuoteZshWord(filepath.Join(flow.env.dir, n+".conf"))
}

// profileRows is _ccm_profile_rows: ID<TAB>kind<TAB>detail<TAB>marker per
// profile, rendered from the one description walk (#489). accept, when set,
// is the chooser's filter over the profile's fields (GH-790).
func (flow *configFlow) profileRows(active string, types []string, accept func(map[string]string) bool) []string {
	var rows []string
	descs, _ := flow.describeProfiles(active, types, accept)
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
func (flow *configFlow) menuProfile(types ...string) (string, bool) {
	rows := flow.profileRows(flow.env.profiles.active(), types, nil)
	if len(rows) == 0 {
		switch {
		case len(flow.env.profiles.confNames()) == 0:
			flow.env.err(noProfilesMsg)
		case len(types) > 0:
			flow.env.err("no compatible profiles for this command. Run: ccmorph add <profile>")
		default:
			flow.env.err("no saved profiles. Run: ccmorph add <profile>")
		}
		return "", false
	}
	v, rc := ui.Select("search", "Profile", strings.Join(rows, "\n"), "all", ops.FzfInstallStep)
	return v, rc == 0 && v != ""
}

// effortRows mirrors profile.Efforts, lowest to highest, one "<level>\t<description>"
// per line (#264).
const effortRows = "low\tFastest, least thorough\nmedium\tBalanced\nhigh\tMore reasoning\nxhigh\tEven more reasoning\nmax\tMost reasoning, slowest"

// valueRows is _ccm_value_rows. base and key, when set, preview an unsaved endpoint.
func (flow *configFlow) valueRows(slot, name string, preview ...string) (string, bool) {
	switch slot {
	case "model":
		f, ok := flow.env.profiles.readRaw(name)
		if !ok {
			return "", false
		}
		switch f["type"] {
		case "apikey":
			listing, ok := (&contextProjector{env: flow.env}).modelsJSON(name, preview...)
			if !ok {
				return "", false
			}
			rows, ok := ops.GwModels(flow.env.conf(name), true, listing)
			if !ok {
				// The exclusions, not the endpoint, are what removed every model;
				// say so and name the list to shorten (#862).
				if ops.ExclusionsLeaveNone(flow.env.conf(name), listing) {
					flow.env.err(ops.ExclusionsRefusal(name, flow.env.conf(name)))
				} else {
					flow.env.err(ops.NoUsableModel(name))
				}
				return "", false
			}
			return modelRows(rows), true
		case "sub", "token":
			return nativeAliases(), true
		case "provider":
			var rows []string
			for _, v := range store.SavedProviderModels(filepath.Join(flow.env.profileDirs, name, ".claude.json")) {
				rows = append(rows, v+"\tSaved provider model")
			}
			return strings.Join(rows, "\n"), true
		}
		return "", true
	case "effort":
		return effortRows, true
	}
	flow.env.err("no picker for '" + slot + "'")
	return "", false
}

// chooseValue is _ccm_choose_value: effort is a fixed menu, models are searchable.
func chooseValue(slot, prompt, rows, display string) (string, int) {
	if slot != "effort" {
		return ui.Select("search", prompt, rows, display, ops.FzfInstallStep)
	}
	var labeled []string
	for _, row := range ui.SplitRows(rows) {
		value := ui.RowID(row)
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
	return ui.Select("native", prompt, strings.Join(labeled, "\n"), "labels", ops.FzfInstallStep)
}

// pickValue is _ccm_pick_value: choose a model or effort for a saved profile.
func (flow *configFlow) pickValue(slot, name string) (string, bool) {
	return flow.pickRows(slot, name, "", "all", func(rows string) (string, string) {
		return title(slot) + " — " + name, rows
	})
}

// pickLaunchModel is the model picker of `run -i`: the saved model first, as
// the Keep row `set model -i` opens on, so Enter alone means the saved model
// (#377). The custom-ID escape stays with the commands that can save one; a
// profile with nothing saved opens the plain catalogue, titled so.
// unserved, when set, is a saved model the gateway cannot serve: the heading names it.
func (flow *configFlow) pickLaunchModel(name, saved, unserved string) (string, bool) {
	heading := "Model — " + name
	switch {
	case unserved != "":
		heading += " (" + unserved + " is not served here)"
	case saved == "":
		heading += " (none saved)"
	}
	return flow.pickRows("model", name, saved, "labels", func(rows string) (string, string) {
		return heading, strings.Join(menuRows("model", saved, "", "", rows, saved != "", false), "\n")
	})
}

// pickRows is the walk the two catalogue pickers share: read the slot's rows,
// refuse an empty catalogue with the one sentence, open the menu the caller
// builds from those rows, and answer a leave once. keep is what the menu's
// @keep row stands for; an empty keep means no such row was offered, so a
// catalogue value literally spelled @keep stays the answer.
func (flow *configFlow) pickRows(slot, name, keep, display string, menu func(rows string) (string, string)) (string, bool) {
	rows, ok := flow.valueRows(slot, name)
	if !ok {
		return "", false
	}
	if rows == "" {
		flow.env.err("No saved model list. Use: ccmorph config " + name + " to enter a custom ID.")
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
func (flow *configFlow) defaultRows(slot, name, typ string, preview ...string) string {
	if slot == "model" && typ == "apikey" {
		say("Loading models from the selected endpoint…")
	}
	rows, _ := flow.valueRows(slot, name, preview...)
	if slot == "model" && rows == "" {
		say("Model list unavailable. Keep the current default or enter a custom model ID.")
	}
	return rows
}

// valueMenu is the menu every default picker opens: the current value first,
// the catalogue without it, and a custom-ID escape for models. keep offers the
// keep row even when nothing is set, as config can keep the unsaved state —
// worded as what keeping it means at launch (#381).
// kept is true when the answer keeps current — the Keep row, or Enter at the
// custom-ID prompt — rather than naming a value (#862).
func (flow *configFlow) valueMenu(slot, name, current, typ, base, rows string, keep bool) (value string, kept, ok bool) {
	menu := menuRows(slot, current, typ, base, rows, keep, true)
	choice, rc := chooseValue(slot, "Default "+slot+" — "+name, strings.Join(menu, "\n"), "labels")
	if rc != 0 {
		return "", false, false
	}
	switch choice {
	case "@keep":
		return current, true, true
	case "@custom":
		answer, rc := ui.Input("Custom model ID (Enter keeps current): ", false)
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
func (flow *configFlow) pickModelDefault(name string) (string, bool) {
	f, ok := flow.env.profiles.readRaw(name)
	if !ok {
		return "", false
	}
	current := flow.env.profiles.accountModel(name)
	// A leave is answered by the picker's own Cancelled line (#280): no usage line here.
	v, _, ok := flow.valueMenu("model", name, current, f["type"], f["base_url"], flow.defaultRows("model", name, f["type"]), current != "")
	return v, ok
}

func say(msg string) { fmt.Fprintln(os.Stderr, msg) }

// requireProfile is the verb preamble: the profile chooser a left-out or -i
// slot opens, limited to types when given, then judgeProfile's refusals.
func (flow *configFlow) requireProfile(name *string, verb string, types ...string) bool {
	if *name == "" || interactive(*name) {
		picked, ok := flow.menuProfile(types...)
		if !ok {
			return false
		}
		*name = picked
	}
	return flow.env.judgeProfile(*name, verb)
}
