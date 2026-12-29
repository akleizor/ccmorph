package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

var goos = runtime.GOOS

var routeDefaults = []string{
	"CLAUDE_CODE_MODEL_CAPABILITIES=-mid_conv_system,-mid_conv_tool_change,-per_turn_effort",
	"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1",
	"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1",
}

// triggerEnv reads the compaction percentage, output reserve, and flag that
// disables the 1M context window as the engine interprets them.
func (flow *contextProjector) triggerEnv(penv []string) (pct, maxout string, no1m bool) {
	for _, e := range penv {
		k, v, _ := strings.Cut(e, "=")
		switch k {
		case "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":
			pct = v
		case "CLAUDE_CODE_MAX_OUTPUT_TOKENS":
			maxout = engineInt(v)
		case "CLAUDE_CODE_DISABLE_1M_CONTEXT":
			no1m = wire.EngineBool(v)
		}
	}
	return
}

func (flow *contextProjector) compactionPercent() (string, bool) {
	if !paths.Exists(flow.env.env.policy) {
		return "75", true
	}
	n, ok := ops.PolicyPct(flow.env.env.policy)
	if !ok {
		flow.env.err("invalid fleet context policy: " + flow.env.env.policy)
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}

func (flow *contextProjector) hazardSet(name, budget, ceiling, settings string, penv []string) []string {
	sources := []string{settings}
	if settings == "" {
		sources = flow.env.settingsSources(name)
	}
	any := false
	for _, s := range sources {
		any = any || paths.IsFile(s)
	}
	if !any || !paths.IsFile(flow.env.conf(name)) {
		return nil
	}
	pct, maxout, no1m := flow.triggerEnv(penv)
	rows, err := ops.HazardSet(ops.HazardIn{Profile: name, Budget: budget, Ceiling: ceiling, Sources: sources,
		PctRaw: pct, RawOut: strings.TrimSpace(maxout), No1m: no1m, Conf: flow.env.conf(name),
		PctInEnv: envHas(penv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil
	}
	return rows
}

// contextProjection carries per-launch settings inputs and the probe callback.
type contextProjection struct {
	metered    bool
	usageHook  string
	chosen     map[string]bool
	startProbe func(string)
}

// contextPlanner computes context windows, reads launch diagnostics, and
// projects profile settings for a single launch pass.
type contextPlanner struct{ env *runtimeEnv }

// contextEnv is the window, compaction and settings half of a launch: the env
// it adds, the projection of the profile's settings, and its advisories.
func (flow *contextProjector) contextEnv(name string, penv []string, explicit, defaultModel, launchModel string,
	resumeCarried, needsAdapter, isProvider, subcommand, userAutoCompact bool, projection contextProjection) ([]string, bool) {
	cp := contextPlanner{env: flow.env}
	penv, window := cp.planContextWindow(name, penv, explicit, defaultModel, needsAdapter, isProvider)
	userACW, pacw := effectiveContextACW(penv, window)

	penv, advisories, withhold, ok := cp.applyContextDiagnostics(name, penv, pacw, window.ceiling, needsAdapter || isProvider, userAutoCompact, projection.chosen)
	if !ok {
		return nil, false
	}
	launchEnv, acwArg := contextLaunchSettings(window, launchModel, userACW, explicit != "" || resumeCarried, userAutoCompact, advisories)
	for _, kv := range launchEnv {
		if !slices.Contains(flow.env.env.launchEnv, kv[0]) {
			flow.env.err("undeclared launch key " + kv[0])
			return nil, false
		}
		penv = wire.WithEnvVar(penv, kv[0], kv[1])
	}
	if !cp.projectContextSettings(name, acwArg, penv, subcommand, projection) {
		return nil, false
	}
	if withhold {
		gen := filepath.Join(flow.env.profileDirs, name, settingscompose.GeneratedFile)
		if paths.IsFile(gen) {
			if rows := flow.hazardSet(name, pacw, window.ceiling, gen, penv); len(rows) > 1 {
				ops.WithholdFatal(gen, rows[1:], window.model)
			}
		}
	}
	if window.refresh && !projection.metered && projection.startProbe != nil {
		projection.startProbe(name)
	}
	return penv, true
}

type contextWindow struct {
	model, ceiling, derived, saved string
	modelACW                       map[string]int64
	refresh                        bool
}

func (cp contextPlanner) planContextWindow(name string, penv []string, explicit, defaultModel string, needsAdapter, isProvider bool) ([]string, contextWindow) {
	l := cp.env
	if envHas(penv, "CLAUDE_CODE_MAX_CONTEXT_TOKENS") {
		ceiling := ""
		if value, ok := wire.EnvGet(penv, "CLAUDE_CODE_MAX_CONTEXT_TOKENS"); ok {
			ceiling = engineInt(value)
		}
		plw, _ := (windowReader{env: l}).launchWindow(name, "", false)
		return penv, contextWindow{ceiling: ceiling, saved: field(plw, 6)}
	}

	pbase, _ := wire.EnvGet(penv, "ANTHROPIC_BASE_URL")
	pmodel := cp.contextProbeModel(name, penv, explicit, defaultModel)
	// The probe sizes the window the engine sizes, so it cuts the marker
	// where the engine does (modelid.CutWindowMarker), anywhere in the id.
	plw, modelACW := (windowReader{env: l}).launchWindow(name, modelid.CutWindowMarker(pmodel), needsAdapter || isProvider)
	pwin, refresh := contextProbedWindow(plw, pmodel, needsAdapter, isProvider)
	pceil, setCeiling := contextCeiling(plw, modelACW, pwin, pmodel)
	if setCeiling {
		penv = append(penv, "CLAUDE_CODE_MAX_CONTEXT_TOKENS="+pceil)
		l.log("window ceiling profile=" + name + " tokens=" + pceil)
	}
	derived, refreshUnprobed := cp.deriveContextWindow(name, penv, plw, pwin, pmodel, pbase, needsAdapter, isProvider)
	return penv, contextWindow{model: pmodel, ceiling: pceil, derived: derived, saved: field(plw, 6), modelACW: modelACW, refresh: refresh || refreshUnprobed}
}

func (cp contextPlanner) contextProbeModel(name string, penv []string, explicit, defaultModel string) string {
	l := cp.env
	pmodel, _ := wire.EnvGet(penv, "ANTHROPIC_MODEL")
	if explicit != "" {
		pmodel = explicit
	}
	if pmodel == "" {
		pmodel = defaultModel
	}
	// A tier word resolves to the gateway id behind it — resolveTier, the
	// one spelling (#517) — before the window is probed for it. Nothing
	// mapped keeps the word, and the probe answers for it as it did before.
	if resolved, ok := resolveTier(pmodel,
		func(key string) (string, bool) { return wire.EnvGet(penv, key) },
		func(tier string) (string, bool) { return l.profiles.tierAlias(name, tier) }); ok && resolved != pmodel {
		l.log("alias resolved profile=" + name + " alias=" + pmodel + " model=" + resolved)
		pmodel = resolved
	}
	return pmodel
}

func contextProbedWindow(plw []string, pmodel string, needsAdapter, isProvider bool) (pwin string, refresh bool) {
	if pmodel != "" {
		if _, ok := posInt(field(plw, 1)); ok {
			if field(plw, 2) == "catalogue-bundled" && !isProvider {
				refresh = true
			}
			if needsAdapter || isProvider || field(plw, 2) == "conf-manual" {
				pwin = field(plw, 1)
			}
		}
	}
	return pwin, refresh
}

func contextCeiling(plw []string, modelACW map[string]int64, pwin, pmodel string) (string, bool) {
	pseed := ""
	if pwin != "" && !strings.HasPrefix(pmodel, "claude-") {
		pseed = pwin
	}
	// Every non-claude id shares CLAUDE_CODE_MAX_CONTEXT_TOKENS as its ceiling,
	// while per-model modelSettings.<model>.autoCompactWindow tightens each
	// model (>= 100,000 tokens) dynamically on mid-session /model switches.
	// Keep the process ceiling at the route's largest non-claude window so
	// switching up mid-session is never capped; only a launched model under
	// Claude Code's 100,000 autoCompactWindow floor clamps the env ceiling.
	pceil := field(plw, 5)
	var ceilN int64
	if n, ok := posInt(pceil); ok {
		ceilN = n
	}
	for _, w := range modelACW {
		if w > ceilN {
			ceilN = w
		}
	}
	if seedN, ok := posInt(pseed); ok {
		if seedN < 100_000 {
			ceilN = seedN
		} else if seedN > ceilN {
			ceilN = seedN
		}
	}
	if ceilN > 0 {
		return strconv.FormatInt(ceilN, 10), true
	}
	return pceil, false
}

func (cp contextPlanner) deriveContextWindow(name string, penv, plw []string, pwin, pmodel, pbase string, needsAdapter, isProvider bool) (derived string, refresh bool) {
	l := cp.env
	if _, ok := posInt(pwin); ok {
		if !envHas(penv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
			derived = ops.ClampACW(pwin)
		}
		l.log("window derived profile=" + name + " model=" + pmodel + " tokens=" + pwin)
	} else if (needsAdapter || isProvider) && pmodel != "" {
		if !isProvider && pbase != "" {
			refresh = true
		}
		pdef := ""
		if field(plw, 1) == "" && ordjson.IsDigits(field(plw, 3)) {
			pdef = field(plw, 3)
		}
		if pdef != "" && !envHas(penv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
			derived = ops.ClampACW(pdef)
			l.log("window fallback profile=" + name + " model=" + pmodel + " tokens=" + pdef + " (unprobed)")
		}
		fb := pdef
		if fb == "" {
			fb = "none"
		}
		l.log("window unknown profile=" + name + " model=" + modelid.CutWindowMarker(pmodel) + " fallback=" + fb)
	}
	return derived, refresh
}

func effectiveContextACW(penv []string, window contextWindow) (userACW, pacw string) {
	envACW, _ := wire.EnvGet(penv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW")
	userACW = ops.EffectiveACW(envACW, window.saved, "")
	pacw = userACW
	if pacw == "" {
		pacw = window.derived
	}
	return userACW, pacw
}

type contextDiagnostics struct {
	policyPct, hazardMsg, userHdrs string
	pctInEnv, pctSet, withhold     bool
	hazardDone                     bool
	invariant                      []ops.Record
}

func (cp contextPlanner) readContextDiagnostics(name string, penv []string, pacw, pceil string, routeKeys []string, chosen map[string]bool) contextDiagnostics {
	l := cp.env
	pct, maxout, no1m := (&contextProjector{env: l}).triggerEnv(penv)
	pctInEnv := envHas(penv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")
	hdrKey := ""
	if envHas(penv, "ANTHROPIC_CUSTOM_HEADERS") {
		hdrKey = "ANTHROPIC_CUSTOM_HEADERS"
	}
	policyPct := ""
	if !paths.Exists(l.env.policy) {
		policyPct = "75"
	}
	withhold := withheld() == "1"
	diag := (&contextProjector{env: l}).diagnostics(name, pctInEnv, pct, maxout, no1m, pacw, policyPct, hdrKey, withhold, pceil, routeKeys)
	result := contextDiagnostics{policyPct: policyPct, pctInEnv: pctInEnv, withhold: withhold}
	for _, rec := range diag {
		switch rec.Kind {
		case "pct-set":
			result.pctSet = true
		case "policy":
			result.policyPct = rec.Text
		case "chosen":
			chosen[rec.Text] = true
		case "userset":
			result.userHdrs = rec.Text
		case "hazard":
			result.hazardDone, result.hazardMsg = true, rec.Text
		case "disguised", "unsafe":
			result.invariant = append(result.invariant, rec)
		}
	}
	return result
}

func (cp contextPlanner) applyContextDiagnostics(name string, penv []string, pacw, pceil string, routed, userAutoCompact bool, chosen map[string]bool) ([]string, []string, bool, bool) {
	l := cp.env
	var defaults, routeKeys []string
	if routed {
		defaults = routeDefaults
	}
	for _, d := range defaults {
		if k := strings.SplitN(d, "=", 2)[0]; !envHas(penv, k) {
			routeKeys = append(routeKeys, k)
		}
	}
	diag := cp.readContextDiagnostics(name, penv, pacw, pceil, routeKeys, chosen)
	policyPct := diag.policyPct
	if !userAutoCompact && !diag.pctInEnv && !diag.pctSet {
		if policyPct == "" {
			var ok bool
			if policyPct, ok = (&contextProjector{env: l}).compactionPercent(); !ok {
				return nil, nil, false, false
			}
		}
		penv = append(penv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE="+policyPct)
	}
	for _, d := range defaults {
		k := strings.SplitN(d, "=", 2)[0]
		if !envHas(penv, k) && !chosen[k] {
			penv = append(penv, d)
		}
	}
	if diag.userHdrs != "" {
		for i, e := range penv {
			if v, ok := strings.CutPrefix(e, "ANTHROPIC_CUSTOM_HEADERS="); ok {
				penv[i] = "ANTHROPIC_CUSTOM_HEADERS=" + diag.userHdrs + "\n" + v
			}
		}
	}
	advisories := cp.contextHazardAdvisories(name, pacw, pceil, penv, diag)
	(&contextProjector{env: l}).reportInvariant(name, diag.invariant)
	return penv, advisories, diag.withhold, true
}

func (cp contextPlanner) contextHazardAdvisories(name, pacw, pceil string, penv []string, diag contextDiagnostics) []string {
	l := cp.env
	var advisories []string
	if diag.withhold {
		if diag.hazardDone {
			if diag.hazardMsg != "" {
				advisories = append(advisories, diag.hazardMsg)
			}
		} else if rows := (&contextProjector{env: l}).hazardSet(name, pacw, pceil, "", penv); len(rows) > 0 {
			if msg := ops.HazardMessage(rows, true); msg != "" {
				advisories = append(advisories, msg)
			}
		}
	}
	return advisories
}

func contextLaunchSettings(window contextWindow, launchModel, userACW string, modelPinned, userAutoCompact bool, advisories []string) ([][2]string, []string) {
	launchEnv := [][2]string{}
	if launchModel != "" {
		launchEnv = append(launchEnv, [2]string{"ANTHROPIC_MODEL", launchModel})
	}
	var acwArg []string
	switch {
	case userAutoCompact:
		// Native --autocompact overrides settings.json autoCompactWindow and
		// modelSettings.*.autoCompactWindow in Claude Code; keep any existing
		// derived settings untouched (leaving concurrent sessions intact) and
		// skip CLAUDE_CODE_AUTO_COMPACT_WINDOW (which overrides the CLI flag).
	case modelPinned:
		if window.derived != "" && userACW == "" && window.modelACW[modelid.CutWindowMarker(window.model)] == 0 {
			launchEnv = append(launchEnv, [2]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW", window.derived})
		}
	default:
		if window.derived == "" {
			acwArg = []string{"--acw", "none"}
		} else {
			acwArg = []string{"--acw", window.derived}
		}
		if len(window.modelACW) == 0 {
			acwArg = append(acwArg, "--model-acw", "none")
		}
	}
	if !userAutoCompact && len(window.modelACW) > 0 {
		if raw, err := json.Marshal(window.modelACW); err == nil {
			acwArg = append(acwArg, "--model-acw", string(raw))
		}
	}
	if len(advisories) > 0 {
		launchEnv = append(launchEnv, [2]string{"CCMORPH_ADVISE", ops.Advise("ccmorph: " + strings.Join(advisories, "; "))})
	}
	launchEnv = append(launchEnv, usageTagEnv()...)
	return launchEnv, acwArg
}

func usageTagEnv() [][2]string {
	var out [][2]string
	if task := strings.TrimSpace(os.Getenv("CCMORPH_TASK")); wire.ValidTaskTag(task) {
		out = append(out, [2]string{"_CCMORPH_USAGE_TASK", task})
	}
	if attempt := strings.TrimSpace(os.Getenv("CCMORPH_ATTEMPT")); wire.ValidAttemptTag(attempt) {
		out = append(out, [2]string{"_CCMORPH_USAGE_ATTEMPT", attempt})
	}
	if parent := strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID")); wire.ValidTaskTag(parent) {
		out = append(out, [2]string{"_CCMORPH_USAGE_PARENT", parent})
	}
	return out
}

func (cp contextPlanner) projectContextSettings(name string, acwArg, penv []string, subcommand bool, projection contextProjection) bool {
	l := cp.env
	var rc int
	if !subcommand {
		rc = (&contextProjector{env: l}).prepareAndProject(name, acwArg, penv, projection)
		if rc == 10 {
			return false
		}
	} else {
		saved, src := l.profiles.configStore("model-settings", name, "")
		if src != 0 {
			return false
		}
		rc = (&contextProjector{env: l}).projectSettings(name, saved, acwArg, penv, projection.usageHook)
	}
	if rc != 0 {
		if projection.metered {
			l.err("cannot verify settings for a metered launch; correct the settings and retry")
			return false
		}
		if rc == 3 {
			l.err("'" + name + "' will not start without its settings policy (" + filepath.Join(l.profileDirs, name, settingscompose.PolicyFile) + ")")
			return false
		}
		if gen := filepath.Join(l.profileDirs, name, settingscompose.GeneratedFile); paths.Lexists(gen) && !paths.IsFile(gen) {
			l.err("'" + name + "' has a non-regular settings file (" + gen + ")")
			return false
		}
		l.warn("'" + name + "': using previously generated settings")
	}
	return true
}

func (flow *contextProjector) prepareAndProject(name string, acwArg, penv []string, projection contextProjection) int {
	if projection.metered {
		for _, key := range flow.env.env.backend {
			acwArg = append(acwArg, "--strip", key)
		}
	}
	prepare := flow.env.profiles.storeArgs("prepare-launch", name, "")
	prepare.Materialize = (profileSetup{env: flow.env}).settingsArgv(projection.usageHook, "materialize", name, projectionArgs(acwArg, penv)...)
	_, rc := flow.env.profiles.runStore(prepare, os.Stderr)
	switch rc {
	case 0:
		return 0
	case 11, 12, 13:
		flow.env.err("could not generate settings for '" + name + "'")
		return rc - 10
	}
	return 10
}

func (flow *contextProjector) projectSettings(name, saved string, acwArg, penv []string, usageHook string) int {
	argv := (profileSetup{env: flow.env}).settingsArgv(usageHook, "materialize", name, append([]string{"--saved", saved}, projectionArgs(acwArg, penv)...)...)
	// The projection writes the profile layer, so it takes the profile's live
	// lock — the launch's own descriptor when it holds one — rather than a
	// second process's wait on it (#939).
	rc := settingscompose.MainWithLive(argv, os.Stderr, store.LiveFile(flow.env.profileDirs, name))
	// The projection writes the settings the store reads — for a profile
	// never launched, the generated settings are its layer — so the memoized
	// reads read them again (#478).
	flow.env.profiles.cache.storeReads = nil
	if rc != 0 {
		flow.env.err("could not generate settings for '" + name + "'")
		return rc
	}
	return 0
}

// waitProbe joins one process the pass started; a variable so a test can watch
// the join without racing the child (#983).
var waitProbe = func(cmd *exec.Cmd) { _ = cmd.Wait() }

// probeNudge sizes the profile's unsized models beside the session, logged,
// never before it: the pass keeps the probe off its critical path and joins it
// before returning (awaitProbes). Callers outside a pass — add and the
// --probe-nudge stage — return without waiting, as they always have.
func (flow *contextProjector) probeNudge(name string) *exec.Cmd {
	bin := filepath.Join(flow.env.libexec, "ccmorph-core")
	if !paths.IsExecutable(bin) {
		return nil
	}
	flow.env.logInit()
	f, err := paths.OpenRegularFile(flow.env.logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		f, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	cmd := exec.Command(bin, "cli", "models", "probe", "--declared-only", "--profile", name, "--deadline", "30")
	cmd.Env = append(os.Environ(), flow.env.handoff()...)
	cmd.Stdout, cmd.Stderr = f, f
	err = cmd.Start()
	if f != nil {
		f.Close()
	}
	if err != nil {
		return nil
	}
	return cmd
}

// awaitProbes joins every sizing probe the pass started, so nothing it spawned
// outlives it: a launch pass leaves no process of its own behind. The probe's
// own --deadline bounds the wait.
func (flow *sessionState) awaitProbes() {
	flow.mu.Lock()
	probes := flow.run.probes
	flow.run.probes = nil
	flow.mu.Unlock()
	for _, cmd := range probes {
		waitProbe(cmd)
	}
}

// diagnostics answers every read-only question a launch asks of the merged
// settings layers and the profile's files in one core call: NUL-framed
// `<kind>\t<text>` records. The invariant half reads only a regular
// settings.json beside an existing conf.
func (flow *contextProjector) diagnostics(name string, pctInEnv bool, pct, maxout string, no1m bool, budget, policyPct, hdrKey string, hazard bool, ceiling string, routeKeys []string) []ops.Record {
	settings := filepath.Join(flow.env.profileDirs, name, settingscompose.GeneratedFile)
	if !paths.IsRegular(settings) || !paths.IsFile(flow.env.conf(name)) {
		settings = ""
	}
	return ops.LaunchDiagnostics(ops.DiagIn{Source: ops.DiagSource{Paths: flow.env.settingsSources(name), Settings: settings, ProfileConf: flow.env.conf(name), Profile: name}, Keys: append(append([]string{}, routeKeys...), flow.env.env.tuning...),
		EnvPct: pct, MaxOut: maxout, Budget: budget,
		Policy: flow.env.env.policy, PolicyPct: policyPct, HdrKey: hdrKey, Ceiling: ceiling,
		PctInEnv: pctInEnv, No1m: no1m, Hazard: hazard, Withheld: withheld() == "1"})
}

func (s *sessionState) contextProjection() contextProjection {
	s.run.chosen = make(map[string]bool)
	return contextProjection{metered: s.routes.adapter.ticket.Metered(), usageHook: s.routes.providerSnapshot().usageHook, chosen: s.run.chosen, startProbe: s.startProbe}
}

func (s *sessionState) startProbe(name string) {
	if cmd := (&contextProjector{env: s.env}).probeNudge(name); cmd != nil {
		s.mu.Lock()
		s.run.probes = append(s.run.probes, cmd)
		s.mu.Unlock()
	}
}
