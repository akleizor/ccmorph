package cli

import (
	"fmt"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/util"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/profile"
)

// grid is _ccm_grid: a label column of width w, wrapping a long label onto its own line.
func grid(w int, label, value string) {
	if len(label) > w {
		fmt.Printf("  %s\n  %-*s %s\n", label, w, "", value)
		return
	}
	fmt.Printf("  %-*s %s\n", w, label, value)
}

// inspect is `ccmorph inspect [profile|-i]`: what a profile launches as, each
// value named with its source.
func (l *launcher) inspect(args []string) int {
	active := l.active()
	name := active
	if len(args) > 0 {
		name = args[0]
	}
	if !l.requireProfile(&name, "inspect") {
		return 1
	}
	// The zsh read the conf alone and validated nothing: inspect is the
	// read-only view a broken profile is diagnosed from, so it must show the
	// conf `list` shows. Validation stays at launch and hop.
	f, ok := l.readRaw(name)
	if !ok {
		return 1
	}
	typ, base, tag := f["type"], f["base_url"], f["tag"]
	pctConf := f["env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"]

	head := l.bold + name + l.reset + "  " + l.dim + profile.KindLabel(typ, f["provider"])
	if tag != "" {
		head += " · " + tag
	}
	if name == active {
		head += " · default profile"
	}
	fmt.Println(head + l.reset)
	fmt.Println()
	if base != "" {
		// Masked like every other line that names the endpoint (GH-1038).
		// The older style trimmed https:// off the shown URL, and a person
		// pasting that form back into add's endpoint question was refused:
		// the line now shows the URL exactly as the commands take it (#1248).
		grid(10, "endpoint", shownEndpoint(base))
	}

	// The conf's own model= line, already read above, is the row's value. The
	// store is asked only when the conf is silent, because its get reads a
	// genuinely different value: the merged default, which the shared settings
	// seed into a profile whose conf has no model of its own (#478).
	model := f["model"]
	if model == "" {
		merged, rc := l.configStore("get", name, "model")
		if rc != 0 {
			return 1
		}
		model = merged
	}
	from := ""
	if model != "" {
		from = l.modelOrigin(name) // #862: this profile's, or ~/.claude/settings.json's
	}
	if model != "" {
		grid(10, "model", model+"  "+l.dim+from+l.reset)
	} else if util.Maskable(typ, base) {
		// A gateway with no saved model is asked which one at every launch —
		// the picker opens on a plain run too, so Claude Code never chooses (#360).
		grid(10, "model", l.dim+"— none saved; "+unsavedModelWords(typ, base)+l.reset)
	} else {
		grid(10, "model", l.dim+"— "+unsavedModelWords(typ, base)+l.reset)
	}

	effort, rc := l.configStore("get", name, "effort")
	if rc != 0 {
		return 1
	}
	if effort != "" {
		grid(10, "effort", effort+"  "+l.dim+"profile default"+l.reset)
	} else {
		grid(10, "effort", l.dim+"— "+unsavedEffortWords+l.reset)
	}
	if ms, rc := l.configStore("model-settings", name, ""); rc == 0 {
		for _, r := range util.EffortRows(ms) {
			fmt.Printf("  effort:%s %s  (profile override)\n", r.Model, r.Effort)
		}
	}

	// The picker's exclusions, read where a session that misbehaves is diagnosed (#862).
	if ex := f["excluded_models"]; ex != "" {
		grid(10, "excluded", strings.ReplaceAll(ex, ",", ", ")+"  "+l.dim+"excluded_models — left out of every model picker"+l.reset)
	}

	// Window only when it is a probed fact about a routed model: an unprobed
	// default is not reported as though it were measured. A hand-saved pin is
	// a measured fact too — the resolver already ranks it first, and inspect
	// used to print the catalogue's estimate beside a pin the same command
	// had just saved, under a header that promises "where each came from"
	// (#1248, finding 3). A provider route is asked for the same record: it
	// has no probe, so its row appears only when a hand did set a count.
	if model != "" && (typ == "apikey" || typ == "provider") {
		tok, unprobed, source := "", "1", "probed"
		manual := false
		if l.migrateState() {
			if win := l.coreNoCeiling(l.windowEnv(name), "model-window", name, model); win != "" {
				if w, un, lbl, ok := util.WindowLabel(win); ok && w != "" && !strings.ContainsAny(w+lbl, " \t\n") {
					tok, unprobed = w, "0"
					if un {
						unprobed = "1"
					}
					manual = lbl == "manual"
					source = lbl
					if manual {
						// The same words the public context read uses for the
						// resolver's manual source (#1248).
						source = "set by hand"
					}
				}
			}
		}
		// A ceiling set by hand in the profile's env is the cap every model
		// launches under — launch keeps it instead of deriving the window — so it
		// is the window this line shows, named by its key: the count `ccmorph
		// context` answers (#372).
		if c, ok := envCeiling(f); ok {
			tok, unprobed, source, manual = strconv.FormatInt(c, 10), "0", "manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)", true
		}
		n, err := strconv.ParseInt(tok, 10, 64)
		known := err == nil && n > 0 && unprobed == "0"
		switch {
		case typ == "apikey":
			if known {
				pct, ok := l.effectivePct(name, pctConf)
				if !ok {
					return 1
				}
				grid(10, "window", ctxwindow.Commas(n)+"  "+l.dim+source+" · compaction target "+pct+"%"+l.reset)
			} else {
				grid(10, "window", l.dim+"unknown · compacts early to stay safe"+l.reset)
			}
		case manual && known:
			grid(10, "window", ctxwindow.Commas(n)+"  "+l.dim+source+l.reset)
		}
	}

	if _, native := nativeBase(base); native {
		grid(10, "protocol", "native Anthropic")
	} else {
		grid(10, "protocol", "automatic — cached compatibility or validation at launch")
	}
	// The one promise only this option makes, and no other row names: the
	// session's history does not outlive it (#292).
	if f["private"] == "1" {
		grid(10, "history", "deleted when the session ends  "+l.dim+"private=1"+l.reset)
	}

	// Masking is a promise about what leaves the machine, so it gets a row
	// whatever the profile: on, off, or not available on the route — and a
	// plain word when the setting is on where nothing is masked (#293). The
	// off state says what that means and names the switch, so the row can be
	// read without already knowing the setting (#384).
	maskVal, maskable := f["env.CCMORPH_MASK"], util.Maskable(typ, base)
	maskOn, maskBad := util.MaskOn(maskVal)
	switch {
	case maskable && maskOn:
		grid(10, "masking", "on  "+l.dim+"— secrets reach the endpoint as placeholders"+l.reset)
	case maskable && maskBad:
		grid(10, "masking", "env.CCMORPH_MASK="+maskVal+"  "+l.dim+"— a launch refuses this value (must be 1 or 0)"+l.reset)
	case maskable:
		grid(10, "masking", "off  "+l.dim+"— secrets reach the endpoint as they are; env.CCMORPH_MASK=1 sends them as placeholders"+l.reset)
	case maskOn:
		grid(10, "masking", "env.CCMORPH_MASK="+maskVal+"  "+l.dim+"— not available on this route, nothing is masked"+l.reset)
	default:
		grid(10, "masking", "not available on this route")
	}
	fmt.Println()
	// A saved model is what a plain launch of every kind starts (as
	// ANTHROPIC_MODEL), so the line names it whatever the type, as the model
	// row above does (#389).
	if model != "" {
		fmt.Println("  " + l.dim + "launches as" + l.reset + "  claude --model " + model)
	} else {
		// The same words the model row above reads (#381): what a launch of
		// this profile does with no model saved.
		fmt.Println("  " + l.dim + "launches as" + l.reset + "  claude " + l.dim + "(" + unsavedModelWords(typ, base) + ")" + l.reset)
	}
	return 0
}

// effectivePct is _ccm_effective_compaction_percent.
func (l *launcher) effectivePct(name, conf string) (string, bool) {
	if v, ok := util.EffectivePct(conf, l.settingsSources(name)); ok {
		return v, true
	}
	return l.compactionPercent()
}
