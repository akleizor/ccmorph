package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/util/bridge"
)

// grid prints a label and value in columns, putting labels wider than w on
// their own line.
func grid(w int, label, value string) {
	if len(label) > w {
		fmt.Printf("  %s\n  %-*s %s\n", label, w, "", value)
		return
	}
	fmt.Printf("  %-*s %s\n", w, label, value)
}

// inspect is `ccmorph inspect [profile|-i]`: what a profile launches as, each
// value named with its source.
func (flow *verbCLI) inspect(args []string) int {
	active := flow.env.profiles.active()
	name := active
	if len(args) > 0 {
		name = args[0]
	}
	if !(&configFlow{env: flow.env}).requireProfile(&name, "inspect") {
		return 1
	}
	// The zsh read the conf alone and validated nothing: inspect is the
	// read-only view a broken profile is diagnosed from, so it must show the
	// conf `list` shows. Validation stays at launch and hop.
	f, ok := flow.env.profiles.readRaw(name)
	if !ok {
		return 1
	}
	p := inspectPrinter{env: flow.env}
	p.printHeader(name, active, f)
	model, ok := p.printDefaults(name, f)
	if !ok || !p.printWindow(name, model, f) {
		return 1
	}
	p.printLaunch(model, f)
	return 0
}

// inspectPrinter renders the sections of `ccmorph inspect`.
type inspectPrinter struct{ env *runtimeEnv }

func (p inspectPrinter) printHeader(name, active string, f map[string]string) {
	l := p.env
	typ, base, tag := f["type"], f["base_url"], f["tag"]
	head := l.colors.bold + name + l.colors.reset + "  " + l.colors.dim + profile.KindLabel(typ, f["provider"])
	if tag != "" {
		head += " · " + tag
	}
	if name == active {
		head += " · default profile"
	}
	fmt.Println(head + l.colors.reset)
	fmt.Println()
	if base != "" {
		// Masked like every other line that names the endpoint (GH-1038);
		// the trim is inspect's own older style, kept.
		grid(10, "endpoint", strings.TrimPrefix(shownEndpoint(base), "https://"))
	}
	if typ == "provider" {
		grid(10, "bridge", bridge.BridgeDriverForIn(l.dir, f["provider"]).DisplayBinary())
	}
}

func (p inspectPrinter) printDefaults(name string, f map[string]string) (string, bool) {
	l := p.env
	typ, base := f["type"], f["base_url"]
	// The conf's own model= line, already read above, is the row's value. The
	// store is asked only when the conf is silent, because its get reads a
	// genuinely different value: the merged default, which the shared settings
	// seed into a profile whose conf has no model of its own (#478).
	model := f["model"]
	if model == "" {
		merged, rc := l.profiles.storeGet(name, "model", os.Stderr)
		if rc != 0 {
			return "", false
		}
		model = merged
	}
	from := ""
	if model != "" {
		from = profileGuard{env: l}.modelOrigin(name) // #862: this profile's, or ~/.claude/settings.json's
	}
	if model != "" {
		grid(10, "model", model+"  "+l.colors.dim+from+l.colors.reset)
	} else if ops.Maskable(typ, base) {
		// A gateway with no saved model is asked which one at every launch —
		// the picker opens on a plain run too, so Claude Code never chooses (#360).
		grid(10, "model", l.colors.dim+"— none saved; "+ui.UnsavedModelWords(ops.Maskable(typ, base))+l.colors.reset)
	} else {
		grid(10, "model", l.colors.dim+"— "+ui.UnsavedModelWords(ops.Maskable(typ, base))+l.colors.reset)
	}

	effort, rc := l.profiles.storeGet(name, "effort", os.Stderr)
	if rc != 0 {
		return "", false
	}
	if effort != "" {
		grid(10, "effort", effort+"  "+l.colors.dim+"profile default"+l.colors.reset)
	} else {
		grid(10, "effort", l.colors.dim+"— "+ui.UnsavedEffortWords+l.colors.reset)
	}
	if ms, rc := l.profiles.storeModelSettings(name, os.Stderr); rc == 0 {
		for _, r := range store.EffortRows(ms) {
			fmt.Printf("  effort:%s %s  (profile override)\n", r.Model, r.Effort)
		}
	}

	// The picker's exclusions, read where a session that misbehaves is diagnosed (#862).
	if ex := f["excluded_models"]; ex != "" {
		grid(10, "excluded", strings.ReplaceAll(ex, ",", ", ")+"  "+l.colors.dim+"excluded_models — left out of every model picker"+l.colors.reset)
	}
	return model, true
}

func (p inspectPrinter) printWindow(name, model string, f map[string]string) bool {
	l := p.env
	// Window only when it is a probed fact about a routed model: an unprobed
	// default is not reported as though it were measured.
	if model == "" || (f["type"] != "apikey" && f["type"] != "provider") {
		return true
	}
	n, manual := envCeiling(f)
	source := "manual (env.CLAUDE_CODE_MAX_CONTEXT_TOKENS)"
	// A ceiling set by hand in the profile's env is the cap every model
	// launches under — launch keeps it instead of deriving the window — so it
	// is the window this line shows, named by its key: the count `ccmorph
	// context` answers (#372).
	if !manual {
		rec := (windowReader{env: l}).modelWindow(name, model)
		if !rec.Unprobed {
			n, source = rec.Window, windowLabel(rec)
		}
	}
	if n > 0 {
		pct, ok := (&verbCLI{env: l}).effectivePct(name, f["env.CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"])
		if !ok {
			return false
		}
		grid(10, "window", ctxwindow.Commas(n)+"  "+l.colors.dim+source+" · compaction target "+pct+"%"+l.colors.reset)
	} else {
		grid(10, "window", l.colors.dim+"unknown · compacts early to stay safe"+l.colors.reset)
	}
	return true
}

func (p inspectPrinter) printLaunch(model string, f map[string]string) {
	l := p.env
	typ, base := f["type"], f["base_url"]
	if _, native := gatewayd.NativeBase(base); native {
		grid(10, "protocol", "native Anthropic")
	} else {
		grid(10, "protocol", "automatic — cached compatibility or validation at launch")
	}
	// The one promise only this option makes, and no other row names: the
	// session's history does not outlive it (#292).
	if f["private"] == "1" {
		grid(10, "history", "deleted when the session ends  "+l.colors.dim+"private=1"+l.colors.reset)
	}
	if prep := f["prepare_cmd"]; prep != "" {
		grid(10, "prepare", prep)
	}

	// Masking is a promise about what leaves the machine, so it gets a row
	// whatever the profile: on, off, or not available on the route — and a
	// plain word when the setting is on where nothing is masked (#293). The
	// off state says what that means and names the switch, so the row can be
	// read without already knowing the setting (#384).
	maskVal, maskable := f["env.CCMORPH_MASK"], ops.Maskable(typ, base)
	maskOn, maskBad := ops.MaskOn(maskVal)
	switch {
	case maskable && maskOn:
		grid(10, "masking", "on  "+l.colors.dim+"— secrets reach the endpoint as placeholders"+l.colors.reset)
	case maskable && maskBad:
		grid(10, "masking", "env.CCMORPH_MASK="+maskVal+"  "+l.colors.dim+"— a launch refuses this value (must be 1 or 0)"+l.colors.reset)
	case maskable:
		grid(10, "masking", "off  "+l.colors.dim+"— secrets reach the endpoint as they are; env.CCMORPH_MASK=1 sends them as placeholders"+l.colors.reset)
	case maskOn:
		grid(10, "masking", "env.CCMORPH_MASK="+maskVal+"  "+l.colors.dim+"— not available on this route, nothing is masked"+l.colors.reset)
	default:
		grid(10, "masking", "not available on this route")
	}
	fmt.Println()
	// A saved model is what a plain launch of every kind starts (as
	// ANTHROPIC_MODEL), so the line names it whatever the type, as the model
	// row above does (#389).
	if model != "" {
		fmt.Println("  " + l.colors.dim + "launches as" + l.colors.reset + "  claude --model " + model)
	} else {
		// The same words the model row above reads (#381): what a launch of
		// this profile does with no model saved.
		fmt.Println("  " + l.colors.dim + "launches as" + l.colors.reset + "  claude " + l.colors.dim + "(" + ui.UnsavedModelWords(ops.Maskable(typ, base)) + ")" + l.colors.reset)
	}
}

// effectivePct reads the profile's compaction percentage or falls back to the
// launch environment.
func (flow *verbCLI) effectivePct(name, conf string) (string, bool) {
	if v, ok := ops.EffectivePct(conf, flow.env.settingsSources(name)); ok {
		return v, true
	}
	return (&contextProjector{env: flow.env}).compactionPercent()
}
