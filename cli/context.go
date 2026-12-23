package cli

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/akleizor/ccmorph/settingscompose"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

var goos = runtime.GOOS

var routeDefaults = []string{
	"CLAUDE_CODE_MODEL_CAPABILITIES=-mid_conv_system,-mid_conv_tool_change,-per_turn_effort",
	"CLAUDE_CODE_DISABLE_ADVISOR_TOOL=1",
	"CLAUDE_CODE_ALWAYS_ENABLE_EFFORT=1",
}

func engineInt(v string) string {
	if n, ok := util.EngineInt(v); ok {
		return strconv.FormatInt(n, 10)
	}
	return ""
}

// triggerEnv is _ccm_trigger_env: the env's compaction percentage, output
// reserve and 1M kill switch, read as the engine reads them.
func (l *launcher) triggerEnv(penv []string) (pct, maxout, no1m string) {
	for _, e := range penv {
		k, v, _ := strings.Cut(e, "=")
		switch k {
		case "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":
			pct = v
		case "CLAUDE_CODE_MAX_OUTPUT_TOKENS":
			maxout = engineInt(v)
		case "CLAUDE_CODE_DISABLE_1M_CONTEXT":
			no1m = v
		}
	}
	if no1m != "" {
		raw := no1m
		no1m = ""
		if util.EngineBool(raw) {
			no1m = "1"
		}
	}
	return
}

func (l *launcher) compactionPercent() (string, bool) {
	if _, err := os.Stat(l.policy); err != nil {
		return "75", true
	}
	n, ok := util.PolicyPct(l.policy)
	if !ok {
		l.err("invalid fleet context policy: " + l.policy)
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}

func (l *launcher) hazardSet(name, budget, ceiling, settings string, penv []string) []string {
	return l.hazardSetWithCoverage(name, budget, ceiling, settings, penv, nil, false)
}

func (l *launcher) hazardSetWithCoverage(name, budget, ceiling, settings string, penv []string, modelACW map[string]int64, envACW bool) []string {
	sources := []string{settings}
	if settings == "" {
		sources = l.settingsSources(name)
	}
	any := false
	for _, s := range sources {
		any = any || paths.IsFile(s)
	}
	if !any || !paths.IsFile(l.conf(name)) {
		return nil
	}
	pct, maxout, no1m := l.triggerEnv(penv)
	rows, err := util.HazardSet(util.HazardIn{Profile: name, Budget: budget, Ceiling: ceiling, Sources: sources,
		PctRaw: pct, RawOut: strings.TrimSpace(maxout), No1m: no1m != "", Conf: l.conf(name),
		PctInEnv: envHas(penv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE"), ModelACW: modelACW, EnvACW: envACW})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return nil
	}
	return rows
}

func withheld() string {
	if v := os.Getenv("CCMORPH_WITHHOLD_FATAL"); v != "" {
		return v
	}
	return "0"
}

// contextEnv is the window, compaction and settings half of a launch: the env
// it adds, the projection of the profile's settings, and its advisories.
func (l *launcher) contextEnv(name string, penv []string, explicit, defaultModel, launchModel string,
	resumeCarried, needsAdapter, isProvider, subcommand bool) ([]string, bool) {
	derived, pceil, pmodel := "", "", ""
	refresh, plwRan := false, false
	var plw []string
	var modelACW map[string]int64
	if !envHas(penv, "CLAUDE_CODE_MAX_CONTEXT_TOKENS") {
		pbase := ""
		for _, e := range penv {
			k, v, _ := strings.Cut(e, "=")
			switch k {
			case "ANTHROPIC_BASE_URL":
				pbase = v
			case "ANTHROPIC_MODEL":
				pmodel = v
			}
		}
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
			func(key string) (string, bool) { return envGet(penv, key) },
			func(tier string) (string, bool) { return l.tierAlias(name, tier) }); ok && resolved != pmodel {
			l.log("alias resolved profile=" + name + " alias=" + pmodel + " model=" + resolved)
			pmodel = resolved
		}
		pmodelEnv := pmodel
		if strings.HasPrefix(pmodelEnv, "claude-") {
			pmodelEnv = ""
		}
		// The probe sizes the window the engine sizes, so it cuts the marker
		// where the engine does (modelid.CutWindowMarker), anywhere in the id.
		plw = l.launchWindow(name, modelid.CutWindowMarker(pmodel))
		plwRan = true
		pwin := ""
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
		if needsAdapter || isProvider {
			modelACW = l.launchModelWindows(name, modelid.CutWindowMarker(pmodel))
		}
		pseed := ""
		if pmodelEnv != "" {
			pseed = pwin
		}
		// Every non-claude id shares CLAUDE_CODE_MAX_CONTEXT_TOKENS as its ceiling,
		// while per-model modelSettings.<model>.autoCompactWindow tightens each
		// model (>= 100,000 tokens) dynamically on mid-session /model switches.
		// Keep the process ceiling at the route's largest non-claude window so
		// switching up mid-session is never capped; only a launched model under
		// Claude Code's 100,000 autoCompactWindow floor clamps the env ceiling.
		pceil = field(plw, 5)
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
			pceil = strconv.FormatInt(ceilN, 10)
			penv = append(penv, "CLAUDE_CODE_MAX_CONTEXT_TOKENS="+pceil)
			l.log("window ceiling profile=" + name + " tokens=" + pceil)
		}
		if _, ok := posInt(pwin); ok {
			if !envHas(penv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
				derived = util.ClampACW(pwin)
			}
			l.log("window derived profile=" + name + " model=" + pmodel + " tokens=" + pwin)
		} else if (needsAdapter || isProvider) && pmodel != "" {
			if !isProvider && pbase != "" {
				refresh = true
			}
			pdef := ""
			if field(plw, 1) == "" && digits.MatchString(field(plw, 3)) {
				pdef = field(plw, 3)
			}
			if pdef != "" && !envHas(penv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW") {
				derived = util.ClampACW(pdef)
				l.log("window fallback profile=" + name + " model=" + pmodel + " tokens=" + pdef + " (unprobed)")
			}
			fb := pdef
			if fb == "" {
				fb = "none"
			}
			l.log("window unknown profile=" + name + " model=" + modelid.CutWindowMarker(pmodel) + " fallback=" + fb)
		}
	}
	if pceil == "" {
		for _, e := range penv {
			if v, ok := strings.CutPrefix(e, "CLAUDE_CODE_MAX_CONTEXT_TOKENS="); ok {
				pceil = engineInt(v)
			}
		}
	}
	saved := ""
	if plwRan {
		saved = field(plw, 6)
	} else {
		saved = field(l.launchWindow(name, ""), 6)
	}
	envACW, _ := envGet(penv, "CLAUDE_CODE_AUTO_COMPACT_WINDOW")
	userACW := util.EffectiveACW(envACW, saved, "")
	pacw := userACW
	if pacw == "" {
		pacw = derived
	}

	var defaults, routeKeys []string
	if needsAdapter || isProvider {
		defaults = routeDefaults
	}
	for _, d := range defaults {
		if k := strings.SplitN(d, "=", 2)[0]; !envHas(penv, k) {
			routeKeys = append(routeKeys, k)
		}
	}
	pct, maxout, no1m := l.triggerEnv(penv)
	pctInEnv := envHas(penv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")
	hdrKey := ""
	if envHas(penv, "ANTHROPIC_CUSTOM_HEADERS") {
		hdrKey = "ANTHROPIC_CUSTOM_HEADERS"
	}
	policyPct := ""
	if _, err := os.Stat(l.policy); err != nil {
		policyPct = "75"
	}
	pmodelKey := modelid.CutWindowMarker(pmodel)
	modelCovered := modelACW != nil && modelACW[pmodelKey] >= 100_000
	injectEnvACW := (explicit != "" || resumeCarried) && derived != "" && userACW == "" && !modelCovered
	envACWActive := false
	if envACW != "" {
		_, envACWActive = util.EngineInt(envACW)
	}
	acwShadow := envACWActive || injectEnvACW
	withhold := withheld() == "1"
	diag := l.diagnostics(name, pctInEnv, pct, maxout, no1m, pacw, policyPct, hdrKey, true, pceil, routeKeys, modelACW, acwShadow)
	pctSet, hazardDone := false, false
	hazardMsg, userHdrs := "", ""
	l.chosen = map[string]bool{}
	var invariant []util.Record
	for _, rec := range diag {
		switch rec.Kind {
		case "pct-set":
			pctSet = true
		case "policy":
			policyPct = rec.Text
		case "chosen":
			l.chosen[rec.Text] = true
		case "userset":
			userHdrs = rec.Text
		case "hazard":
			hazardDone, hazardMsg = true, rec.Text
		case "disguised", "unsafe":
			invariant = append(invariant, rec)
		}
	}
	if !pctInEnv && !pctSet {
		if policyPct == "" {
			var ok bool
			if policyPct, ok = l.compactionPercent(); !ok {
				return nil, false
			}
		}
		penv = append(penv, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE="+policyPct)
	}
	for _, d := range defaults {
		k := strings.SplitN(d, "=", 2)[0]
		if !envHas(penv, k) && !l.chosen[k] {
			penv = append(penv, d)
		}
	}
	if userHdrs != "" {
		for i, e := range penv {
			if v, ok := strings.CutPrefix(e, "ANTHROPIC_CUSTOM_HEADERS="); ok {
				penv[i] = "ANTHROPIC_CUSTOM_HEADERS=" + userHdrs + "\n" + v
			}
		}
	}
	var advisories []string
	if hazardDone {
		if hazardMsg != "" {
			advisories = append(advisories, hazardMsg)
		}
	} else if rows := l.hazardSetWithCoverage(name, pacw, pceil, "", penv, modelACW, acwShadow); len(rows) > 0 {
		if msg := util.HazardMessage(rows, withhold); msg != "" {
			advisories = append(advisories, msg)
		}
	}
	l.reportInvariant(name, invariant)

	launchEnv := [][2]string{}
	if launchModel != "" {
		launchEnv = append(launchEnv, [2]string{"ANTHROPIC_MODEL", launchModel})
	}
	acwArg := []string{"--acw", derived}
	if derived == "" {
		acwArg[1] = "none"
	}
	if explicit != "" || resumeCarried {
		acwArg = nil
		if injectEnvACW {
			launchEnv = append(launchEnv, [2]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW", derived})
		}
	}
	if len(modelACW) > 0 {
		if raw, err := json.Marshal(modelACW); err == nil {
			acwArg = append(acwArg, "--model-acw", string(raw))
		}
	} else if explicit == "" && !resumeCarried {
		acwArg = append(acwArg, "--model-acw", "none")
	}
	if len(advisories) > 0 {
		launchEnv = append(launchEnv, [2]string{"CCMORPH_ADVISE", util.Advise("ccmorph: " + strings.Join(advisories, "; "))})
	}
	if task := strings.TrimSpace(os.Getenv("CCMORPH_TASK")); util.ValidTaskTag(task) {
		launchEnv = append(launchEnv, [2]string{"_CCMORPH_USAGE_TASK", task})
	}
	if attempt := strings.TrimSpace(os.Getenv("CCMORPH_ATTEMPT")); util.ValidAttemptTag(attempt) {
		launchEnv = append(launchEnv, [2]string{"_CCMORPH_USAGE_ATTEMPT", attempt})
	}
	if parent := strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID")); util.ValidTaskTag(parent) {
		launchEnv = append(launchEnv, [2]string{"_CCMORPH_USAGE_PARENT", parent})
	}
	for _, kv := range launchEnv {
		if !slices.Contains(l.launchEnv, kv[0]) {
			l.err("undeclared launch key " + kv[0])
			return nil, false
		}
		penv = append(envDrop(penv, kv[0]), kv[0]+"="+kv[1])
	}

	var rc int
	if !subcommand {
		rc = l.prepareAndProject(name, acwArg, penv)
		if rc == 10 {
			return nil, false
		}
	} else {
		saved, src := l.configStore("model-settings", name, "")
		if src != 0 {
			return nil, false
		}
		rc = l.projectSettings(name, saved, acwArg, penv)
	}
	if rc != 0 {
		if l.ticket.Metered() {
			l.err("cannot verify settings for a metered launch; correct the settings and retry")
			return nil, false
		}
		if rc == 3 {
			l.err("'" + name + "' will not start without its settings policy (" + filepath.Join(l.profileDirs, name, "settings.policy.json") + ")")
			return nil, false
		}
		l.warn("'" + name + "': using previously generated settings")
	}
	if os.Getenv("CCMORPH_WITHHOLD_FATAL") == "1" {
		gen := filepath.Join(l.profileDirs, name, settingscompose.GeneratedFile)
		if paths.IsFile(gen) {
			if rows := l.hazardSetWithCoverage(name, pacw, pceil, gen, penv, modelACW, acwShadow); len(rows) > 1 {
				util.WithholdFatal(gen, rows[1:], pmodel)
			}
		}
	}
	if refresh && !l.ticket.Metered() {
		l.probeNudge(name)
	}
	return penv, true
}

// projectionArgs is _ccm_projection_args: the launch's options, then a --strip
// for every key the launch env sets.
func projectionArgs(opts, penv []string) []string {
	out := append([]string{}, opts...)
	for _, e := range penv {
		if k, _, ok := strings.Cut(e, "="); ok {
			out = append(out, "--strip", k)
		}
	}
	return out
}

func (l *launcher) prepareAndProject(name string, acwArg, penv []string) int {
	if l.ticket.Metered() {
		for _, key := range l.backend {
			acwArg = append(acwArg, "--strip", key)
		}
	}
	argv := l.settingsArgv("materialize", name, projectionArgs(acwArg, penv)...)
	for _, item := range argv {
		if strings.Contains(item, "\n") {
			saved, rc := l.configStore("prepare-launch", name, "")
			if rc != 0 {
				return 10
			}
			return l.projectSettings(name, saved, acwArg, penv)
		}
	}
	prepare := l.storeArgs("prepare-launch", name, "")
	prepare.Materialize = strings.Join(argv, "\n")
	_, rc := l.runStore(prepare, os.Stderr)
	switch rc {
	case 0:
		return 0
	case 11, 12, 13:
		l.err("could not generate settings for '" + name + "'")
		return rc - 10
	}
	return 10
}

func (l *launcher) projectSettings(name, saved string, acwArg, penv []string) int {
	argv := l.settingsArgv("materialize", name, append([]string{"--saved", saved}, projectionArgs(acwArg, penv)...)...)
	// The projection writes the profile layer, so it takes the profile's live
	// lock — the launch's own descriptor when it holds one — rather than a
	// second process's wait on it (#939).
	rc := settingscompose.MainWithLive(argv, os.Stderr, util.LiveFile(l.profileDirs, name))
	// The projection writes the settings the store reads — for a profile
	// never launched, the generated settings are its layer — so the memoized
	// reads read them again (#478).
	l.storeReads = nil
	if rc != 0 {
		l.err("could not generate settings for '" + name + "'")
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
func (l *launcher) probeNudge(name string) {
	bin := filepath.Join(l.libexec, "ccmorph-core")
	if fi, err := os.Stat(bin); err != nil || fi.Mode().Perm()&0o111 == 0 {
		return
	}
	l.logInit()
	f, err := os.OpenFile(l.logOrNull(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		f, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	}
	cmd := exec.Command(bin, "context-probe", "--declared-only", "--profile", name, "--deadline", "30")
	cmd.Stdout, cmd.Stderr = f, f
	if cmd.Start() == nil {
		l.mu.Lock()
		l.probes = append(l.probes, cmd)
		l.mu.Unlock()
	}
	f.Close()
}

// awaitProbes joins every sizing probe the pass started, so nothing it spawned
// outlives it: a launch pass leaves no process of its own behind. The probe's
// own --deadline bounds the wait.
func (l *launcher) awaitProbes() {
	l.mu.Lock()
	probes := l.probes
	l.probes = nil
	l.mu.Unlock()
	for _, cmd := range probes {
		waitProbe(cmd)
	}
}

// diagnostics answers every read-only question a launch asks of the merged
// settings layers and the profile's files in one core call: NUL-framed
// `<kind>\t<text>` records. The invariant half reads only a regular
// settings.json beside an existing conf.
func (l *launcher) diagnostics(name string, pctInEnv bool, pct, maxout, no1m, budget, policyPct, hdrKey string, hazard bool, ceiling string, routeKeys []string, modelACW map[string]int64, envACW bool) []util.Record {
	settings := filepath.Join(l.profileDirs, name, settingscompose.GeneratedFile)
	if fi, err := os.Lstat(settings); err != nil || !fi.Mode().IsRegular() || !paths.IsFile(l.conf(name)) {
		settings = ""
	}
	return util.LaunchDiagnostics(util.DiagIn{
		Keys: append(append([]string{}, routeKeys...), l.tuning...), Paths: l.settingsSources(name),
		Settings: settings, ProfileConf: l.conf(name), Profile: name, EnvPct: pct, MaxOut: maxout, Budget: budget,
		Policy: l.policy, PolicyPct: policyPct, HdrKey: hdrKey, Ceiling: ceiling,
		PctInEnv: pctInEnv, No1m: no1m != "", Hazard: hazard, Withheld: withheld() == "1",
		ModelACW: modelACW, EnvACW: envACW})
}

// reportInvariant prints the disguised-id and refuse-before-compaction warnings,
// in the order the diagnostics produced them. A warning, never a refusal.
func (l *launcher) reportInvariant(name string, records []util.Record) {
	for _, rec := range records {
		kind, text := rec.Kind, rec.Text
		switch kind {
		case "disguised":
			l.warn("'" + name + "' uses a disguised model id (capped at 200k) — select " + text)
		case "unsafe":
			for _, line := range strings.Split(text, "\n") {
				if line != "" {
					l.warn("'" + name + "': " + line)
				}
			}
		}
	}
}
