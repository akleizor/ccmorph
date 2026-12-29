package cli

import (
	"context"
	"fmt"
	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/router"
	"github.com/akleizor/ccmorph/util/modelid"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/adapter"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/store"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
)

// probeListing is the launch's key pre-flight probe, a package var so a test can
// answer a listing without a network.
var probeListing = ops.ProbeListing

// reachListing is the launch's reachability probe (#260), a package var so a
// test can answer it without a network.
var reachListing = ops.ReachListing

// reachGatewayStatus is the strict sibling of reachListing, asked by a
// hop before it ends a live session: the same route and bounds, but only an
// HTTP status the endpoint actually sent is an answer. A package var for the
// same reason.
var reachGatewayStatus = ops.ReachGatewayStatus

// probeStatus is ops.ProbeStatus, and probeVerdict is ops.ProbeVerdict: the
// one status switch every probe of a credential reads (#488 spelled it once in
// cli; #516 moved it down so doctor's four route checks read the same one).
// These names keep this package's six call sites — and the table test that
// pins the verdict — on that one definition.
type probeStatus = ops.ProbeStatus

const (
	probeAccepted = ops.ProbeAccepted
	probeRejected = ops.ProbeRejected
	probeSilent   = ops.ProbeSilent
	probeOther    = ops.ProbeOther
)

// launch is one pass of _ccm_launch: nil when the run is over (rc is its status),
// or the relaunch a hop asked for. Resolving the pass and running it are different
// jobs, so launch only joins them.
func (flow *launchController) launch(name string, interactive, native bool, argv []string) (*relayNext, int) {
	// Whatever the pass started, the pass joins before it returns: the sizing
	// probe runs beside the session, but no launch leaves a process behind
	// (#983).
	defer flow.session.awaitProbes()
	plan, rc := flow.resolveLaunch(name, interactive, native, argv)
	if plan == nil {
		return nil, rc
	}
	return flow.runLaunch(plan)
}

// launchPlan is what resolveLaunch settles before any helper or claude starts: the
// profile this pass runs on, the argv claude receives, and every judgement the
// process half would otherwise repeat. It crosses the seam between the two halves.
type launchPlan struct {
	name       string // the profile this pass runs on, "" for a bare launch
	native     bool   // argv already came from a native re-entry
	args       []string
	arity      map[string]string // the option arity table, nil until something needs it
	flags      launchFlags
	subcommand bool

	model launchPlanModel

	needsAdapter bool // the route is a gateway the adapter fronts
	isProvider   bool // the profile's route is a provider bridge
	tag          string

	opensSession bool // the argv opens a session: neither a Claude subcommand nor a print-and-exit printout

	reachWhy string // why the gateway could not be reached, in plain words; "" when it answered or was not asked (#260)

	relayFile string   // the hop relay this pass owns and must clean up
	common    []string // env every pass carries
	penv      []string // the profile's launch env
}

type launchPlanModel struct {
	explicit      string // --model as the person typed it
	resume        string // the session ID named by --resume, whose model can carry forward
	launchID      string // the model this launch carries; empty when the argv names it
	defaultID     string // the profile's saved default
	askedID       string // what the person asked to run, before a send ID replaced it
	resumeCarried bool   // the resumed session's model became the default
}

// launchPlanner resolves argv, profile, route, and model choices for one pass.
type launchPlanner struct{ session *sessionState }

// runtimePrep prepares the profile environment, adapter/bridge, context
// projection, and claude argv for a resolved launchPlan.
type runtimePrep struct{ session *sessionState }

// relayFlow manages hop/reload relay allocation, parsing, and next-pass setup.
type relayFlow struct{ session *sessionState }

// resolveLaunch is the pre-flight half of one pass: it walks argv, settles the
// profile, model and effort, and probes the route's key. A nil plan ends the pass
// with rc; otherwise runLaunch consumes it.
func (flow *launchController) resolveLaunch(name string, interactive, native bool, argv []string) (*launchPlan, int) {
	// One /v1/models answer per pass: the zsh driver re-sourced ccmorph.sh between
	// hops, which reset _ccm_models_memo, so a catalogue that changed since the
	// previous pass reaches the next pass's picker and model checks.
	flow.session.routes.adapter.listings = nil
	flow.env.claudeArgs.help = nil
	planner := launchPlanner{session: flow.session}
	p := launchPlan{name: name, native: native}
	p, interactive, rc := planner.resolveTarget(p, interactive, argv)
	if rc != 0 {
		return nil, rc
	}
	route, rc := planner.readLaunchRoute(p.name)
	if rc != 0 {
		return nil, rc
	}
	p.model.defaultID, p.tag = route.defaultModel, route.tag
	p.needsAdapter, p.isProvider = route.needsAdapter, route.isProvider
	p, rc = planner.readLaunchFlags(p, route.routed)
	if rc != 0 {
		return nil, rc
	}
	if rc := planner.validateLaunchTicket(p); rc != 0 {
		return nil, rc
	}
	p.reachWhy, rc = planner.prepareLaunchRoute(p, route)
	if rc != 0 {
		return nil, rc
	}
	p, rc = planner.chooseLaunchModel(p, route, interactive || p.flags.Interactive)
	if rc != 0 {
		return nil, rc
	}
	p = planner.resolveLaunchModel(p, route.routed)
	p.relayFile, p.common, rc = (relayFlow{session: flow.session}).allocateLaunchRelay(p.name, p.flags.Minimal)
	if rc != 0 {
		return nil, rc
	}
	if p.name != "" {
		var ok bool
		p.penv, ok = (runtimePrep{session: flow.session}).loadLaunchEnvironment(p)
		if !ok {
			os.Remove(p.relayFile)
			return nil, 1
		}
	}
	return &p, 0
}

func (lp launchPlanner) resolveTarget(p launchPlan, interactive bool, argv []string) (launchPlan, bool, int) {
	l := lp.session.env
	name, native := p.name, p.native
	var args []string
	if native {
		args = argv
	} else if len(argv) > 0 {
		var table map[string]string
		if needsTargetArity(argv) {
			table = l.claudeArgs.claudeArity()
		}
		parsed, err := parseLaunchArgv(argv, table)
		if err != nil {
			l.err(err.Error())
			return p, interactive, 2
		}
		if parsed.Profile != "" {
			name = parsed.Profile
		}
		interactive = interactive || parsed.Interactive
		args = parsed.Forward
	}

	resolved, rc := lp.resolveTargetName(name, interactive)
	if rc != 0 {
		return p, interactive, rc
	}
	p.name, p.args = resolved, args
	return p, interactive, 0
}

func needsTargetArity(argv []string) bool {
	for i, a := range argv {
		if a == "--" {
			return false
		}
		if len(a) > 1 && a[0] == '-' && !runFlag(a) && flagAhead(argv[i+1:]) {
			return true
		}
	}
	return false
}

func (lp launchPlanner) resolveTargetName(name string, interactive bool) (string, int) {
	l := lp.session.env
	if interactive && name == "" {
		picked, ok := (&configFlow{env: l}).menuProfile()
		if !ok {
			return "", 1
		}
		if picked == "" {
			l.err("no profile chosen")
			return "", 1
		}
		name = picked
	}
	if name != "" {
		if !profile.ValidName(name) {
			return "", l.badName("run", name)
		}
		return name, 0
	}
	// The same validated resolve every other reader uses: a pointer naming
	// no live profile stops the pass, while a truly absent one keeps the
	// internal bare launch (#1208).
	active, err := l.profiles.resolveDefault()
	if err != nil {
		l.err(err.Error())
		return "", 1
	}
	return active, 0
}

type launchRoute struct {
	defaultModel, tag                string
	base, key, via                   string // a gateway's endpoint, key and profile proxy, for the reach probe (#260)
	prepareCmd                       string
	routed, isProvider, needsAdapter bool
}

func (lp launchPlanner) readLaunchRoute(name string) (launchRoute, int) {
	l := lp.session
	var route launchRoute
	l.routes.setUsageHook("")
	if name != "" {
		if !l.env.exists(name) {
			l.env.noProfile(name)
			return route, 1
		}
		f, ok := l.env.profiles.read(name)
		if !ok {
			return route, 1
		}
		typ, usageRoute := f["type"], f["usage_route"]
		route.prepareCmd = f["prepare_cmd"]
		l.routes.setUsageHook((routeInspector{env: l.env}).usageHookFor(name, typ, usageRoute))
		if pricing := usagePricing(typ, usageRoute); pricing != "" {
			// A turn's row is priced from the models.dev slice on disk; keep it
			// fresh in the background, never on the turn's own path.
			refreshOwnedPrices(pricing)
		}
		switch f["type"] {
		case "apikey":
			route.routed, route.tag = true, f["tag"]
			if _, native := gatewayd.NativeBase(f["base_url"]); !native {
				route.needsAdapter = true
				route.base, route.key = f["base_url"], f["api_key"]
				// The session's own route knob: the adapter's probes and the
				// shim read the conf's spelling alone (adapter environWith).
				route.via = f["env.CCMORPH_UPSTREAM_PROXY"]
			}
		case "provider":
			route.routed, route.isProvider = true, true
			route.tag = f["tag"]
			if route.tag == "" {
				route.tag = f["provider"]
			}
		}
		lp.warnLaunchMask(name, f["env.CCMORPH_MASK"], route.needsAdapter)
		var rc int
		if route.defaultModel, rc = l.env.profiles.configStore("seed-model-defaults", name, "model"); rc != 0 {
			return route, 1
		}
	}
	return route, 0
}

func (lp launchPlanner) warnLaunchMask(name, v string, needsAdapter bool) {
	l := lp.session.env
	// Healthy masking stays silent on stderr (logged to ccmorph.log and
	// reported by ccmorph doctor). Warn only when CCMORPH_MASK is invalid
	// or inactive on a route without a shim (#293, #411).
	if on, bad := ops.MaskOn(v); on || bad {
		switch {
		case bad && needsAdapter:
			l.warn("invalid env.CCMORPH_MASK=" + v + " (expected 1 or 0); shim will refuse launch")
		case bad:
			l.warn("invalid env.CCMORPH_MASK=" + v + " (expected 1 or 0); masking inactive on this route")
		case needsAdapter:
			l.log("masking on profile=" + name)
		default:
			l.warn("env.CCMORPH_MASK=" + v + " is inactive on this route (no shim)")
		}
	}
}

func (lp launchPlanner) readLaunchFlags(p launchPlan, routed bool) (launchPlan, int) {
	l := lp.session.env
	args := p.args
	subcommand := os.Getenv("CCMORPH_SUBCOMMAND_LAUNCH") == "1"
	var table map[string]string
	if needsClaudeArity(args) {
		table = l.claudeArgs.claudeArity()
	}
	flags, err := parseLaunchFlags(routed, args, table)
	if err != nil {
		l.err(err.Error())
		return p, 2
	}
	for _, d := range flags.model.Drop {
		if d >= 1 && d <= len(args) {
			end := min(d+1, len(args))
			args = append(args[:d-1:d-1], args[end:]...)
		}
	}
	// The one decision every route-facing step reads: does this argv open a
	// session at all? A Claude subcommand or a print-and-exit printout opens
	// none, so it judges no route, starts no route process, and passes its
	// arguments through untouched (INTENT promise 6, #650); the arity-aware
	// walk (#334) tells both from a flag-shaped option value.
	opensSession := !subcommand && !opensNoSession(args, table)
	p.args, p.arity, p.flags = args, table, flags
	p.subcommand, p.opensSession = subcommand, opensSession
	p.model.explicit, p.model.resume = flags.model.ID, flags.Resume
	return p, 0
}

func (lp launchPlanner) validateLaunchTicket(p launchPlan) int {
	l := lp.session
	name, args, table := p.name, p.args, p.arity
	opensSession, needsAdapter := p.opensSession, p.needsAdapter
	if l.routes.adapter.ticket.Metered() {
		if !opensSession || name == "" || os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != "" {
			l.env.err("a metered ticket needs a named session outside a Remote Control edge")
			return 1
		}
		if rc := lp.validateMeteredArgs(args, table); rc != 0 {
			return rc
		}
		if l.routes.adapter.ticket.Remaining > 0 {
			refreshOwnedPrices("any")
		}
	} else if l.routes.adapter.ticket != nil && (!opensSession || !needsAdapter || router.Enabled() || os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != "") {
		l.env.err("a guarded launch requires a shim-fronted gateway session without the agent router or Remote Control edge routing; select that route or relaunch without the budget knobs")
		return 1
	}
	return 0
}

func (lp launchPlanner) validateMeteredArgs(args []string, table map[string]string) int {
	l := lp.session.env
	for i := 0; i < len(args); {
		step := stepLaunch(args, table, i)
		if step.opt == "--" {
			break
		}
		opt, val, hasEq := strings.Cut(args[i], "=")
		switch opt {
		case "--bg", "--background":
			l.err("a metered session cannot verify its route with " + opt + "; run in the foreground")
			return 1
		case "--settings":
			advance, rc := lp.validateMeteredSettingsArg(args, i, step, val, hasEq)
			if rc != 0 {
				return rc
			}
			i += advance
			continue
		}
		i += step.wide
	}
	return 0
}

func (lp launchPlanner) validateMeteredSettingsArg(args []string, i int, step launchStep, val string, hasEq bool) (int, int) {
	l := lp.session.env
	if !hasEq {
		if i+1 >= len(args) {
			l.err("a metered session cannot verify --settings without a value")
			return 0, 1
		}
		val = args[i+1]
	}
	if err := validateMeteredSettings(val); err != nil {
		l.err("a metered session refused --settings: " + err.Error())
		return 0, 1
	}
	if !hasEq {
		return max(step.wide, 2), 0
	}
	return step.wide, 0
}

func (lp launchPlanner) prepareLaunchRoute(p launchPlan, route launchRoute) (string, int) {
	l := lp.session
	name, flags, opensSession := p.name, p.flags, p.opensSession
	needsAdapter, isProvider := p.needsAdapter, p.isProvider
	// `claude --bg/--background` detaches and exits immediately, so any helper
	// whose lifetime is bound to this launcher (local adapter, provider bridge,
	// or monthly-budget proxy) would be torn down underneath the live session.
	// Direct Anthropic profiles (sub, token, native apikey) stay supported
	// without an ephemeral agent proxy (INTENT promise 8).
	if opensSession && flags.Background && name != "" {
		if needsAdapter || isProvider {
			l.env.err("cannot run '" + name + "' with --bg/--background: its local adapter or bridge stops when ccmorph exits; run in the foreground (for example inside tmux) or serve it with `ccmorph serve`")
			return "", 1
		}
		if l.proxy.hasMonthlyBudget(name) {
			l.env.err("cannot run '" + name + "' with --bg/--background: its monthly_budget_usd proxy stops when ccmorph exits; run in the foreground")
			return "", 1
		}
	}

	if opensSession && !prepare(l.routes.prepCtx(), l.env, name, route.prepareCmd) {
		return "", 1
	}

	// A gateway launch asks its endpoint first, bounded the way doctor is, so
	// nothing after it can wait on a gateway in silence (#260). Silence ends
	// the launch here; a cause named at once lets it go on as it always has.
	reachWhy := ""
	if needsAdapter && opensSession && l.routes.adapter.profile != name {
		var down bool
		if reachWhy, down = l.routes.reachGateway(name, route.base, route.key, route.via); down {
			return "", util.RCGatewayDown
		}
	}
	return reachWhy, 0
}

type launchModelChoice struct {
	keyRefused bool
	unserved   string
	prompt     bool
}

func (lp launchPlanner) checkLaunchModelChoice(p launchPlan, routeKey string) launchModelChoice {
	l := lp.session.env
	name, explicit, defaultModel := p.name, p.model.explicit, p.model.defaultID
	// The picker could only fail on a gateway just named unreachable, and only
	// a terminal opens it: skipping it keeps the terminal launch on the path
	// the no-terminal one takes, so both end on the same words (#260).
	// A key Claude Code was told to refuse stops the launch at keyApproval; no
	// picker may fetch with that key first and bury the login repair (#862).
	keyRefused := name != "" && routeKey != "" &&
		store.KeyResponse(filepath.Join(l.profileDirs, name), routeKey) == store.KeyRefused
	// A saved alias this gateway maps to no model stops at adapterModel; in a
	// terminal the picker opens instead, saying why, and saves nothing (#862).
	unserved := ""
	if p.needsAdapter && explicit == "" && defaultModel != "" && (&verbCLI{env: l}).unmappedTier(name, defaultModel) != "" {
		unserved = defaultModel
	}
	prompt := shouldPromptLaunchModel(p, unserved, keyRefused)
	return launchModelChoice{keyRefused: keyRefused, unserved: unserved, prompt: prompt}
}

func shouldPromptLaunchModel(p launchPlan, unserved string, keyRefused bool) bool {
	if !p.needsAdapter || !p.flags.model.AskMissing || p.subcommand || p.model.explicit != "" {
		return false
	}
	if p.model.defaultID != "" && unserved == "" {
		return false
	}
	return p.reachWhy == "" && !keyRefused && isTTY(0) && isTTY(2)
}

func (lp launchPlanner) chooseLaunchModel(p launchPlan, route launchRoute, interactive bool) (launchPlan, int) {
	l := lp.session.env
	name, defaultModel := p.name, p.model.defaultID
	choice := lp.checkLaunchModelChoice(p, route.key)
	unserved := choice.unserved
	if choice.prompt {
		if unserved != "" {
			l.err(ops.UnservedTier(name, modelid.TierWord(unserved), (profileGuard{env: l}).modelOrigin(name), nil))
		}
		interactive = true
	}
	if interactive && p.model.explicit == "" && route.routed && !choice.keyRefused {
		if name == "" {
			l.err("-i needs a profile: name one, or set a default with ccmorph use <profile>")
			return p, 2
		}
		// The gateway was just named unreachable and has no list to pick from:
		// the launch ends on that cause and the route check, never a second copy
		// of the sentence and never the saved model -i was asked to replace (#260).
		if p.reachWhy != "" {
			fmt.Fprintf(os.Stderr, "  Check the route: ccmorph doctor %s\n", name)
			return p, 1
		}
		keep := defaultModel
		if unserved != "" {
			keep = "" // a Keep row would offer the alias that cannot start (#862)
		}
		picked, ok := (&configFlow{env: l}).pickLaunchModel(name, keep, unserved)
		if !ok {
			return p, 1
		}
		if picked == "" {
			l.err("no model chosen")
			return p, 1
		}
		p.model.explicit, p.model.launchID = picked, picked
		// The pick answers this launch only; without the keep command the next
		// one asks again, and a person cannot guess why (#360). The id is quoted
		// as a shell would need it: a listing can serve ids like vendor[beta],
		// which a pasted bare word would glob away in zsh. Keeping the saved
		// model is not a pick to keep: the note would send a person to save what
		// is already saved (#377).
		if picked != defaultModel {
			fmt.Fprintf(os.Stderr, "%sccmorph: using %s for this session (save: ccmorph set %s model %s)%s\n",
				l.colors.dim, picked, name, paths.ShellQuote(picked), l.colors.reset)
		}
	}
	return p, 0
}

func (lp launchPlanner) resolveLaunchModel(p launchPlan, routed bool) launchPlan {
	explicit, launchModel := p.model.explicit, p.model.launchID
	skipModel := p.flags.model.Skip || p.model.launchID != ""
	defaultModel, resumeCarried := lp.carryResumeModel(p, routed)
	// What the person asked to run, before a send id or a saved default replaces
	// it: the unserved-id check (#267) judges the request, not the derived id.
	askedModel := explicit
	explicit, defaultModel, launchModel = lp.applySendID(p, explicit, defaultModel, launchModel)
	if !skipModel && defaultModel != "" {
		launchModel = defaultModel
	}
	p.model.explicit, p.model.defaultID, p.model.launchID = explicit, defaultModel, launchModel
	p.model.askedID, p.model.resumeCarried = askedModel, resumeCarried
	return p
}

func (lp launchPlanner) carryResumeModel(p launchPlan, routed bool) (string, bool) {
	l := lp.session
	if !routed || p.model.explicit != "" || p.model.resume == "" {
		return p.model.defaultID, false
	}
	m, ok := l.env.history().resumeModel(p.model.resume)
	if !ok {
		return p.model.defaultID, false
	}
	if (routeInspector{env: l.env}).modelKnown(p.name, m) == 1 {
		fmt.Printf("%sccmorph:%s %s%s%s is not served by %s%s%s; using its default model.\n",
			l.env.colors.yellow, l.env.colors.reset, l.env.colors.bold, m, l.env.colors.reset, l.env.colors.bold, p.name, l.env.colors.reset)
		return p.model.defaultID, false
	}
	return m, true
}

func (lp launchPlanner) applySendID(p launchPlan, explicit, defaultModel, launchModel string) (string, string, string) {
	l := lp.session.env
	target := defaultModel
	if explicit != "" {
		target = explicit
	}
	if !strings.HasPrefix(target, "claude-") || (!p.needsAdapter && !p.isProvider) {
		return explicit, defaultModel, launchModel
	}
	send := (windowReader{env: l}).modelWindow(p.name, target).SendID
	if send == "" || send == target {
		return explicit, defaultModel, launchModel
	}
	l.log("send_id derived profile=" + p.name + " from=" + target + " to=" + send)
	switch {
	case p.flags.model.Explicit:
		fmt.Fprintf(os.Stderr, "%sccmorph: --model %s uses default window — pass --model %s for full window%s\n", l.colors.dim, explicit, send, l.colors.reset)
	case explicit != "":
		explicit, launchModel = send, send
	default:
		defaultModel = send
	}
	return explicit, defaultModel, launchModel
}

func (rf relayFlow) allocateLaunchRelay(name string, minimal bool) (string, []string, int) {
	l := rf.session
	now := time.Now()
	relayID := fmt.Sprintf("%d.%d_%06d.%d", l.env.launcherPID, now.Unix(), now.Nanosecond()/1000, rand.IntN(32768))
	relayFile := filepath.Join(l.env.dir, ".reswitch."+relayID)
	util.GCStale(l.env.dir, l.env.profileDirs, tmpDir(), bridge.LinesNameBridge(l.env.dir))
	if err := os.Remove(relayFile); err != nil && !os.IsNotExist(err) {
		return "", nil, 1
	}
	l.run.launched = name
	if name != "" {
		l.env.log("launch profile=" + name + " relay_id=" + relayID)
	} else {
		l.env.log("launch profile=<none> relay_id=" + relayID)
	}
	plugins := pluginDirs(l.env.libDir)
	if l.routes.adapter.ticket != nil {
		relayID = ""
		plugins = sessionPluginDirs(l.env.libDir, false)
	}
	// --bare and --safe-mode explicitly disable customizations and plugins:
	// strip ccmorph's own plugins and router hooks (even if inherited from a
	// parent ccmorph session) while keeping any caller-supplied entries.
	if minimal {
		plugins = withoutOwn(os.Getenv("CLAUDE_CODE_PLUGIN_DIRS"), filepath.Join(filepath.Dir(l.env.libDir), "share"))
	}
	common := []string{
		"CCMORPH_RELAY_ID=" + relayID,
		"CCMORPH_LIB_DIR=" + l.env.libDir,
		"CLAUDE_CODE_PLUGIN_DIRS=" + plugins,
	}
	return relayFile, common, 0
}

func (rp runtimePrep) loadLaunchEnvironment(p launchPlan) ([]string, bool) {
	l := rp.session
	name := p.name
	// A named profile runs on its own route and credential: nothing the Remote
	// Control edge set up for its own route reaches it, or its adapter, or claude.
	if inEdge() {
		for _, k := range edgeEnv {
			os.Unsetenv(k)
		}
		// Now that the named launch has left the RC edge, apply the host's
		// egress proxy vars from local.sh (loadLocal preserved the edge's
		// loopback proxy at Entry).
		loadLocalProxy(filepath.Join(l.env.dir, "local.sh"), io.Discard)
	} else if os.Getenv("CCMORPH_EDGE_ROUTE_ENV") != "" {
		// local.sh or the caller may already have replaced the edge's loopback
		// HTTPS_PROXY with a host proxy, leaving inEdge() false while the edge's
		// own markers remain set. Clear those markers while keeping the host proxy:
		// leaving CCMORPH_EDGE_ROUTE_ENV set suppresses usage-row for this profile.
		os.Unsetenv("CCMORPH_EDGE_ROUTE_ENV")
		os.Unsetenv("CLAUDE_CODE_TETHER_LIVE")
		if strings.Contains(os.Getenv("NODE_EXTRA_CA_CERTS"), ".rc-bridge") {
			os.Unsetenv("NODE_EXTRA_CA_CERTS")
		}
	}
	penv, ok := l.profileEnvironment(name, func(line string) { fmt.Fprintln(os.Stderr, line) })
	if !ok {
		return nil, false
	}
	if !p.isProvider {
		if k, ok := envGet(penv, "ANTHROPIC_API_KEY"); ok && k != "" {
			if !rp.approveLaunchKey(p, penv, k) {
				return nil, false
			}
		}
	}
	return penv, true
}

func (rp runtimePrep) approveLaunchKey(p launchPlan, penv []string, k string) bool {
	l := rp.session
	name, opensSession, needsAdapter := p.name, p.opensSession, p.needsAdapter
	// Claude Code asks whether to use ANTHROPIC_API_KEY on a profile's first
	// launch and highlights No; ccmorph records the answer before it starts
	// (#236). A key that was refused earlier stops the launch here, before
	// any request, with the one command that records a new answer.
	if !(profileSetup{env: l.env}).keyApproval(name, k) {
		return false
	}
	// A native endpoint has no model picker, so nothing asked Anthropic
	// whether the key works before Claude Code opened a session that dies
	// on its first message (#255). A gateway's listing is asked anyway —
	// for served ids and context — but with the status thrown away, so a
	// key the gateway rejected read as no listing at all and the launch
	// waited on an adapter whose every request repeated the rejection
	// (#374). Both ask the way doctor does — only a rejection stops the
	// launch, so a network that stays silent or answers anything else
	// keeps out of the way — with the wording a gateway profile already
	// gets. A launch that opens no session — a Claude subcommand, or its
	// version or help printout, told from a flag-shaped option value by
	// the same arity-aware walk the flags get (#334) — passes its
	// arguments through untouched (INTENT promise 6) and has no first
	// message for a rejected key to kill, so it keeps out of the way too.
	if opensSession {
		base, _ := envGet(penv, "ANTHROPIC_BASE_URL")
		if !needsAdapter {
			base, _ = gatewayd.NativeBase(base)
			if _, code := probeListing(base, k, "anthropic-version: 2023-06-01"); probeVerdict(code) == probeRejected {
				rejected, _ := strconv.Atoi(code)
				l.env.err(listingFailure(name, profile.RedactURL(base), rejected))
				return false
			}
		} else {
			// Doctor's own request for a gateway — no anthropic-version
			// header — so what doctor calls a rejection, launch does too.
			body, code := probeListing(base, k)
			switch probeVerdict(code) {
			case probeRejected:
				rejected, _ := strconv.Atoi(code)
				l.env.err(listingFailure(name, profile.RedactURL(base), rejected))
				return false
			case probeAccepted:
				// The listing this pass was about to fetch anyway is
				// already in hand, so the happy path still asks the
				// route once.
				l.routes.rememberListing(base, k, strings.TrimRight(body, "\n"))
			}
		}
	}
	return true
}

// runLaunch is the process half of one pass: it folds the profile's settings,
// starts or stops the adapters and bridges the plan names, runs claude, and reads
// the relay file a hop left behind.
func (flow *launchController) runLaunch(p *launchPlan) (*relayNext, int) {
	pass, rc := (runtimePrep{session: flow.session}).prepareClaudePass(*p)
	if rc != 0 {
		return nil, rc
	}
	rcClaude := flow.session.runClaude(pass.env, pass.args)
	flow.session.proxy.swapAgents(nil).stop()
	flow.session.run.activeSession = nil
	relayFile := p.relayFile
	if flow.session.forwardedSig() != 0 {
		os.Remove(relayFile)
		flow.env.log(fmt.Sprintf("signal %d forwarded to claude; no relay", flow.session.forwardedSig()))
		return nil, rcClaude
	}
	if p.name != "" {
		flow.env.log(fmt.Sprintf("exit rc=%d profile=%s relay_file_exists=%s", rcClaude, p.name, yesNo(paths.IsFile(relayFile))))
	} else {
		flow.env.log(fmt.Sprintf("exit rc=%d profile=<none> relay_file_exists=%s", rcClaude, yesNo(paths.IsFile(relayFile))))
	}
	return (relayFlow{session: flow.session}).handleRelayExit(*p, pass.arity, rcClaude)
}

func discardLaunchRelay(p launchPlan) int {
	os.Remove(p.relayFile)
	return 1
}

func (rp runtimePrep) prepareNamedRuntime(p launchPlan) ([]string, int) {
	l := rp.session
	name, isProvider, opensSession := p.name, p.isProvider, p.opensSession
	penv := p.penv
	var ok bool
	(profileSetup{env: l.env}).foldSettings(name)
	l.routes.stopForeignBridge(name, isProvider)
	// A launch that opens no session starts no route process: the bridge and
	// the adapter exist to serve the session, and there is none (#650). Its
	// arguments reach claude on the profile's own environment.
	if isProvider && opensSession {
		provider := l.routes.providerSnapshot()
		if provider.active != name {
			if !l.routes.providerStart(name) {
				return nil, discardLaunchRelay(p)
			}
			provider = l.routes.providerSnapshot()
		}
		if penv, ok = l.route(penv, provider.port, provider.key, false); !ok {
			return nil, discardLaunchRelay(p)
		}
	}
	base, _ := envGet(penv, "ANTHROPIC_BASE_URL")
	key := authKey(penv)
	if !rp.validateRuntimeModels(p, penv, base, key) {
		return nil, discardLaunchRelay(p)
	}
	if opensSession {
		if rc := rp.projectLaunchPicker(p, base, key); rc != 0 {
			return nil, rc
		}
	}
	penv, rc := rp.prepareLaunchAdapter(p, penv, base, key)
	if rc != 0 {
		return nil, rc
	}
	return rp.finishNamedRuntime(p, penv)
}

func (rp runtimePrep) validateRuntimeModels(p launchPlan, penv []string, base, key string) bool {
	l := rp.session
	name, askedModel := p.name, p.model.askedID
	judgesModels := (p.needsAdapter || p.isProvider) && p.opensSession && (p.model.resume == "" || p.native)
	// A gateway that answers its listing knows what it serves. Refusing the
	// request here keeps the failure before Claude opens, where the first
	// message would otherwise fail with the gateway's own confusing words
	// (#267). A provider route's bridge answers the same listing, so its
	// explicit --model is judged the same way: the tier word resolves
	// through the env, and a concrete id the bridge does not carry is a
	// session that would 400 on its first message. A --model given to
	// `ccmorph run` is judged with or without --resume. `_ccm_launch -a ...
	// --resume` is the relaunch entry point other tools call, whose unserved
	// id still starts Claude Code, and an in-process hop already judged its
	// model in cli/hop.go. A subcommand's --model belongs to claude's own
	// verb, as does a printout's (#650).
	if askedModel != "" && judgesModels {
		if cf, ok := l.env.profiles.readQuiet(name); ok {
			if listing, ok := l.routes.listing(base, key); ok {
				if msg, refuse := ops.ServedRefusal(listing, askedModel, cf["model_map"], name); refuse {
					l.env.err(msg)
					return false
				}
			}
		}
	}
	if len(p.flags.model.Fallbacks) > 0 && judgesModels {
		if !l.validateFallbackModels(name, penv, p.flags.model.Fallbacks, base, key) {
			return false
		}
	}
	return true
}

func (rp runtimePrep) projectLaunchPicker(p launchPlan, base, key string) int {
	l := rp.session
	name, defaultModel, tag, explicit := p.name, p.model.defaultID, p.tag, p.model.explicit
	// The listing fetch, its unsized probe and the picker all speak to the
	// session about to open: a launch that opens none asks the route nothing,
	// so a dead endpoint cannot stall or refuse it (#650).
	if listing, ok := l.routes.listing(base, key); ok {
		l.env.noteUnservedMappings(name, listing)
		if unsized, ok := try(l.env, "listing-has-unsized", func() bool {
			return l.routes.adapter.ticket == nil && store.ListingHasUnsized(l.env.conf(name), listing)
		}); l.routes.adapter.ticket == nil && (!ok || unsized) {
			l.env.logInit()
			// Bound the requests and the profile lock together (#757). Failure
			// leaves sizing to a later launch; it cannot block the session.
			windowCall(windowReader{env: l.env}, "size listing", name, func() int {
				ctx, cancel := context.WithTimeout(context.Background(), ctxwindow.DefaultDeadline)
				defer cancel()
				return ctxwindow.SizeListing(ctx, io.Discard, name, listing, base, key, nil)
			})
			delete(l.env.profiles.cache.storeReads, name)
			delete(l.env.profiles.cache.confReads, name)
		}
	}
	switch l.projectPicker(name, base, key, defaultModel, tag, explicit) {
	case pickerUnreached:
		// A gateway that answers nothing empties the picker only for the
		// length of its silence (#723): the listing is waited on, and if the
		// route never speaks the pass ends naming it, in the class a caller
		// can tell from a crash — never with the picker's config message.
		if !l.routes.awaitListing(name, base, key) {
			l.env.err(listingFailureWhy(name, profile.RedactURL(base), 0, p.reachWhy))
			fmt.Fprintf(os.Stderr, "  Check the route: ccmorph doctor %s\n", name)
			return util.RCGatewayDown
		}
		if l.projectPicker(name, base, key, defaultModel, tag, explicit) != pickerDone {
			return 1
		}
	case pickerRefused:
		return 1
	}
	return 0
}

func (rp runtimePrep) prepareLaunchAdapter(p launchPlan, penv []string, base, key string) ([]string, int) {
	l := rp.session
	name := p.name
	var ok bool
	if p.needsAdapter && p.opensSession {
		if l.routes.adapter.profile != name || l.routes.adapter.lease.Dead() {
			if rc := rp.startLaunchAdapter(p, penv, base, key); rc != 0 {
				return nil, rc
			}
		}
		if penv, ok = l.route(penv, "", "", true); !ok {
			return nil, discardLaunchRelay(p)
		}
		if l.routes.adapter.ticket.Metered() {
			if addr, _ := envGet(penv, "ANTHROPIC_BASE_URL"); l.routes.adapter.guardedStop == nil || l.routes.adapter.port == "" || addr != "http://127.0.0.1:"+l.routes.adapter.port {
				l.env.err("metered gateway did not select its private listener; session not started")
				return nil, discardLaunchRelay(p)
			}
		}
	} else if !p.needsAdapter {
		l.routes.adapterStop()
	}
	return penv, 0
}

func (rp runtimePrep) startLaunchAdapter(p launchPlan, penv []string, base, key string) int {
	l := rp.session
	l.routes.adapterStop()
	// No model given or saved, a listing that names no chat model, and
	// no cached protocol: the adapter has nothing to start. Say so in
	// the picker's and doctor's words before it is asked (#862).
	if p.model.explicit == "" && p.model.defaultID == "" {
		if listed := l.routes.listed(base, key); ops.NoModelToPick(l.env.conf(p.name), listed) {
			if _, known := adapter.TranslatorVerdict(base, l.env.profileDirs, "", listed); !known {
				l.env.err(ops.NoUsableModel(p.name))
				return 1
			}
		}
	}
	model, ok := l.adapterModel(p.name, penv, p.model.explicit, p.model.defaultID)
	if !ok {
		return 1
	}
	if !l.routes.adapterStart(p.name, model) {
		return discardLaunchRelay(p)
	}
	return 0
}

func (rp runtimePrep) finishNamedRuntime(p launchPlan, penv []string) ([]string, int) {
	l := rp.session
	name, flags, opensSession := p.name, p.flags, p.opensSession
	needsAdapter, isProvider := p.needsAdapter, p.isProvider
	if len(penv) == 0 {
		l.env.err("profile '" + name + "' produced no environment")
		return nil, discardLaunchRelay(p)
	}
	var ok bool
	if penv, ok = (&contextProjector{env: l.env}).contextEnv(name, penv, p.model.explicit, p.model.defaultID, p.model.launchID, p.model.resumeCarried, needsAdapter, isProvider, p.subcommand, flags.UserAutoCompact, l.contextProjection()); !ok {
		return nil, 1
	}
	// The route stands up beside the session, so only a launch that opens one
	// may say it is ready (#650).
	if opensSession && (needsAdapter || isProvider) && isTTY(2) {
		os.Stderr.WriteString("ccmorph: Gateway ready; starting Claude Code…\n")
	}
	if p.model.resume != "" {
		l.env.history().carrySessionFor(p.model.resume, filepath.Join(l.env.profileDirs, name, "projects"), sanitizeForeignThinkingFor(l.env.conf(name), isProvider))
	}
	setLayers := rp.selectedTuningLayers()
	if rp.needsAgentProxy(p) {
		penv = l.proxy.agentProxyEnv(name, penv)
		if penv == nil {
			return nil, discardLaunchRelay(p)
		}
	}
	env := append(append(penv, "CCMORPH_SET_ENV="+strings.Join(setLayers, " ")), p.common...)
	// The last line before claude starts: the person's first-run answers are
	// carried into this profile (#258), and on a hop that crossed profiles,
	// what could not be carried names the safe answer to the question that
	// still meets the resumed session. Seeding can lose the live lock, so the
	// re-check inside personAnswers gates the start (#185, #205).
	if !(profileSetup{env: l.env}).personAnswers(name, l.run.relayCrossed) {
		return nil, discardLaunchRelay(p)
	}
	return env, 0
}

func (rp runtimePrep) selectedTuningLayers() []string {
	l := rp.session
	setLayers := []string{}
	for _, k := range l.env.env.tuning {
		if l.run.chosen[k] {
			setLayers = append(setLayers, k)
		}
	}
	return setLayers
}

func (rp runtimePrep) needsAgentProxy(p launchPlan) bool {
	l := rp.session
	if !p.opensSession || p.flags.Background {
		return false
	}
	if l.routes.adapter.ticket != nil && !l.routes.adapter.ticket.Metered() {
		return false
	}
	return !p.flags.Minimal || l.routes.adapter.ticket.Metered() || l.proxy.hasMonthlyBudget(p.name)
}

type claudePass struct {
	env, args []string
	arity     map[string]string
}

func (rp runtimePrep) prepareClaudePass(p launchPlan) (claudePass, int) {
	l := rp.session
	if p.name == "" {
		return rp.prepareBarePass(p), 0
	}
	env, rc := rp.prepareNamedRuntime(p)
	if rc != 0 {
		return claudePass{}, rc
	}
	args, table := rp.launchEffort(p)
	args, table = l.inheritResumePermission(args, p.model.resume, p.flags, p.opensSession, table)
	if p.opensSession {
		isPriv := false
		if cf, ok := l.env.profiles.readQuiet(p.name); ok {
			isPriv = cf["private"] == "1"
		}
		l.run.activeSession = &sessionRecord{
			Profile:   p.name,
			SessionID: p.model.resume,
			Flags:     append([]string{}, p.flags.Relay...),
			Private:   isPriv,
		}
	}
	return claudePass{env: env, args: args, arity: table}, 0
}

func (rp runtimePrep) launchEffort(p launchPlan) ([]string, map[string]string) {
	l := rp.session
	name, flags := p.name, p.flags
	args, table := p.args, p.arity
	// The saved effort must be the level the session starts at (#356), not a
	// settings key Claude Code ignores for a model it knows: a launch that
	// opens a new conversation carries the profile's own level on the argv.
	// The person's typed --effort already decided, a resume keeps the effort
	// of the conversation it resumes (a hop hands its own over), and a
	// subcommand or a print-and-exit run keeps its arguments untouched
	// (INTENT promise 6). The model whose row decides is the one the session
	// runs at — the model the person typed or picked, send-derived when the
	// route rewrote it, else the saved default the launch carries: a --model
	// leaves launchModel empty (INTENT promise 2). The installed Claude Code
	// must document the flag: a key it ignores is still better than an argv
	// it rejects — so its help is consulted only once a level is actually
	// there to pass.
	effortModel := p.model.explicit
	if effortModel == "" {
		effortModel = p.model.launchID
	}
	if !flags.UserEffort && !flags.Resuming && p.opensSession {
		if lvl := l.env.profiles.savedEffort(name, effortModel); lvl != "" {
			if table == nil {
				table = l.env.claudeArgs.claudeArity()
			}
			if table["--effort"] == "value" {
				args = insertOption(args, "--effort", lvl)
			}
		}
	}
	return args, table
}

func (rp runtimePrep) prepareBarePass(p launchPlan) claudePass {
	l := rp.session
	resume, flags, opensSession := p.model.resume, p.flags, p.opensSession
	edge := nestedEdgeEnv("CLAUDE_CODE_DISABLE_ADVISOR_TOOL", "CLAUDE_CODE_MODEL_CAPABILITIES", "CLAUDE_CODE_ALWAYS_ENABLE_EFFORT")
	l.routes.stopForeignBridge("", false)
	if resume != "" {
		l.env.history().carrySessionFor(resume, filepath.Join(paths.ClaudeHome(), "projects"), true)
	}
	args, table := l.inheritResumePermission(p.args, resume, flags, opensSession, p.arity)
	if opensSession {
		l.run.activeSession = &sessionRecord{
			SessionID: resume,
			Flags:     append([]string{}, flags.Relay...),
		}
	}
	return claudePass{env: append(edge, p.common...), args: args, arity: table}
}

func (rf relayFlow) handleRelayExit(p launchPlan, table map[string]string, rcClaude int) (*relayNext, int) {
	l := rf.session
	name, relayFile := p.name, p.relayFile
	rs, err := ops.ReadRelay(relayFile)
	if err == ops.ErrNoRelay {
		l.env.log("normal exit (no relay)")
		if name != "" {
			l.resumeHint(name)
		}
		return nil, rcClaude
	} else if err != nil {
		l.env.err(err.Error())
		return nil, 1
	}
	if !rf.validRelayTarget(rs) {
		l.env.err("invalid relay signal")
		return nil, 1
	}
	to := rs.Profile
	if to != "" {
		f, ok := l.env.profiles.read(to)
		if !ok {
			return nil, 1
		}
		if !l.setupDir(to, f["type"], liveRefuse) {
			return nil, 1
		}
	}
	next := &relayNext{args: append([]string{}, p.flags.Relay...), profile: to, session: rs.Session, reload: rs.Reload}
	next = rf.relayConversation(next, rs, table)
	next.crossed = (name != to) && (name == "" || to == "" || !paths.SameFile(l.env.conf(name), l.env.conf(to)))
	return next, 0
}

func (rf relayFlow) validRelayTarget(rs ops.Relay) bool {
	l := rf.session.env
	if rs.Session == "" {
		return false
	}
	if !rs.Reload && rs.Profile == "" {
		return false
	}
	if rs.Profile != "" && (!profile.ValidName(rs.Profile) || !l.exists(rs.Profile)) {
		return false
	}
	return true
}

func (rf relayFlow) relayConversation(next *relayNext, rs ops.Relay, table map[string]string) *relayNext {
	l := rf.session
	// Claude Code cannot resume a session whose transcript holds no conversation
	// yet: a hop before the first message would hand it an empty id and end at
	// Claude Code's own "No conversation found" (#288). Start the target on a
	// new conversation instead.
	if transcript, ok := l.env.history().sessionFile(rs.Session); ok && ops.HasConversation(transcript) {
		// When the session recorded a live permission mode in its transcript
		// (e.g. after a mid-session Shift+Tab toggle), let the resumed pass
		// inherit that live mode instead of replaying stale launch-time flags —
		// provided the installed claude supports the mode flag needed to restore it.
		if mode, hasMode := ops.ResumePermissionMode(transcript); hasMode && len(next.args) > 0 {
			if table == nil {
				table = l.env.claudeArgs.claudeArity()
			}
			if (mode == "bypassPermissions" && (table["--dangerously-skip-permissions"] == "flag" || table["--permission-mode"] == "value")) ||
				(mode != "bypassPermissions" && table["--permission-mode"] == "value") {
				next.args = stripPermissionModeRelay(next.args)
			}
		}
		if rs.Model != "" {
			next.args = append(next.args, "--model", rs.Model)
		}
		if rs.Effort != "" {
			next.args = append(next.args, "--effort", rs.Effort)
		}
		next.args = append(next.args, "--resume", rs.Session)
	} else {
		if rs.Model != "" {
			next.args = append(next.args, "--model", rs.Model)
		}
		if rs.Effort != "" {
			next.args = append(next.args, "--effort", rs.Effort)
		}
		next.fresh = true
	}
	return next
}

// refreshOwnedPrices keeps the models.dev slice on disk fresh for a later hook.
// The launch calls it in the background, never on a turn's own path; it is a
// variable so a test can prove the hook builder starts no fetch.
var refreshOwnedPrices = func(pricing string) { go shim.RefreshOwnedPrices(pricing) }

// edgeEnv is what ccmorph-rc's session_env sets for the edge's route: its proxy,
// proxy exemption, CA, the route's thread setting and the record a nested launch reads.
var edgeEnv = []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "NODE_EXTRA_CA_CERTS", "CLAUDE_CODE_TETHER_LIVE", "CCMORPH_EDGE_ROUTE_ENV"}
