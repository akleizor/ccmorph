package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/cli/gatewayd"
	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/cli/ui"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// context is `ccmorph models context <profile> <model> [tokens|auto]`.
func (flow *contextProjector) context(args []string) int {
	name, model, value, hasValue, rc := parseContextArgs(flow, args)
	if rc != 0 {
		return rc
	}
	if hasValue {
		return (quotaCLI{env: flow.env}).setModelContext(name, model, value)
	}
	_, fields, err := ctxwindow.ReadConf(flow.env.conf(name))
	if err != nil {
		flow.env.err(err.Error())
		return 1
	}
	rec := ctxwindow.NewInputs(fields).Resolve(model)
	n, label, unprobed := rec.Window, windowLabel(rec), rec.Unprobed
	if n <= 0 {
		flow.env.err("no context window could be read for " + model)
		return 1
	}
	// A ceiling set by hand in the profile's env is the cap every model
	// launches under: launch keeps it instead of deriving the model window, so
	// it is the count this read answers, whatever the resolver found.
	f, _ := flow.env.profiles.readQuiet(name)
	if v, ok := envCeiling(f); ok {
		n, label, unprobed = v, "manual", false
	}
	// A model the route does not serve has nothing to discover, so the default
	// is all it could ever answer: it is named instead (#268). A pin set by
	// hand still reads back, and a route whose listing cannot be read keeps
	// answering.
	if label != "manual" && (routeInspector{env: flow.env}).listingKnown(name, model) == 1 {
		flow.env.err(notServedAdvice(model, name, f["type"]))
		return 1
	}
	fmt.Println(contextAnswer(name, model, n, label, unprobed))
	return 0
}

func parseContextArgs(flow *contextProjector, args []string) (name, model, value string, hasValue bool, rc int) {
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) > 1 {
		model = args[1]
	}
	if !(&configFlow{env: flow.env}).requireProfile(&name, "models context") {
		return "", "", "", false, 1
	}
	if model == "" || model == "-i" || model == "--interactive" {
		picked, ok := (&configFlow{env: flow.env}).pickValue("model", name)
		if !ok {
			return "", "", "", false, 1
		}
		model = picked
	}
	var rest []string
	if len(args) > 2 {
		rest = args[2:]
	}
	if len(rest) > 1 {
		flow.env.err("usage: " + usageLine("models context"))
		return "", "", "", false, 2
	}
	if !ctxwindow.ValidModel(model) {
		flow.env.err("context model id is invalid")
		return "", "", "", false, 1
	}
	if len(rest) > 0 {
		return name, model, rest[0], true, 0
	}
	return name, model, "", false, 0
}

// quotaCLI executes context-limit writes and quota/spend reporting.
type quotaCLI struct{ env *runtimeEnv }

func (q quotaCLI) setModelContext(name, model, value string) int {
	l := q.env
	err, ok := windowCall(windowReader{env: l}, "set context", name, func() error { return ctxwindow.SetContext(name, model, value) })
	if !ok {
		return 1
	}
	if err != nil {
		l.err(err.Error())
		return 1
	}
	delete(l.profiles.cache.confReads, name)
	delete(l.profiles.cache.storeReads, name)
	pinned, numeric := ctxwindow.ParseTokens(value)
	what := "set to automatic"
	if numeric {
		what = "set to " + strconv.FormatInt(pinned, 10) + " tokens"
	}
	fmt.Fprintf(os.Stdout, "%s: %s context %s (new sessions)\n", name, model, what)
	if numeric && !(pinned >= 100000 && pinned <= 1_000_000) {
		fmt.Fprintln(os.Stderr, "Limit saved. New sessions use it: the model's auto-compact window is sized from it, clamped into the 100,000–1,000,000 tokens Claude Code supports, and the session's context cap is the route's largest window, this limit included — set a value in that range, or auto, for a limit that is applied without clamping.")
	}
	// Only a successful listing can say the saved model is absent.
	_, cols := ui.TermSize()
	for _, line := range warnLines((&contextProjector{env: l}).unlistedWarning(name, model, value), cols) {
		fmt.Fprintln(os.Stderr, line)
	}
	return 0
}

// unlistedWarning is what the set form says when the route does not carry the
// model just pinned (#370): the old check read the discovered table, which
// stays empty whenever nothing could be sized, so a model the gateway lists was
// warned about like a made-up name. "" says nothing: a non-numeric value pins
// no limit, a listing that cannot be read does not rule the model out, and a
// provider is asked through the record its probe fills, not the listing its own
// credentials cannot read. A conf this warning cannot read names itself with
// the skip line every reader shares (GH-1138): the save kept the pin, so the
// set path says why the listing question goes unanswered — on main the drops
// below left a refused conf pinning its model in silence (INTENT 8).
func (flow *contextProjector) unlistedWarning(name, model, value string) string {
	if _, numeric := ctxwindow.ParseTokens(value); !numeric {
		return ""
	}
	f, err := flow.env.profiles.readProfile(name, func(string) {})
	if err != nil {
		return ops.SkipNotice(name, (&configFlow{env: flow.env}).repair(name, err))
	}
	if f["type"] == "provider" {
		_, merged, err := ctxwindow.ReadConf(flow.env.conf(name)) // carries the probe's record
		if err != nil {
			return ops.SkipNotice(name, (&configFlow{env: flow.env}).repair(name, err))
		}
		if ctxwindow.RouteKnown(merged, model) {
			return ""
		}
		return unlistedWarningText(model, name, "provider")
	}
	if !flow.contextUnlisted(name, model, f) {
		return ""
	}
	return unlistedWarningText(model, name, f["type"])
}

// contextUnlisted is whether the route's own listing — the one `ccmorph models`
// prints — does not carry want (#370). It asks with the id as spelled, so a
// model the map rewrites still counts through its target; ops.ModelServed
// keeps judging the target, because that is what a session runs. A key with no
// Base URL talks to api.anthropic.com, the listing `ccmorph models` reads
// there — not the launch check that calls every claude-* id served.
func (flow *contextProjector) contextUnlisted(name, want string, f map[string]string) bool {
	if f == nil || profile.Validate(name, f) != nil {
		return false
	}
	base := f["base_url"]
	if f["type"] == "apikey" {
		// Only an apikey profile's empty base means Anthropic's own; a token
		// profile carries no base to default.
		base, _ = gatewayd.NativeBase(base)
	}
	return ops.ContextServed(want, f["type"], base, f["model_map"], f["api_key"]) == ops.ServedNo
}

// quota is `ccmorph quota [profile] [--json]`. Each secret reaches the core on
// stdin, never in argv.
func (flow *contextProjector) quota(args []string) int {
	q := quotaCLI{env: flow.env}
	if len(args) >= 2 && args[0] == "spend" && args[1] == "--task" {
		return q.taskSpend(args)
	}
	asJSON, only := false, ""
	for _, a := range args {
		switch {
		case a == "--json":
			asJSON = true
		case only != "":
			return (profileGuard{env: flow.env}).extraArg("quota", a)
		default:
			only = a
		}
	}
	names := flow.env.profiles.confNames()
	if only != "" {
		// A word the validator refuses that is exactly a conf on disk is the
		// skipped profile a listing names: it takes the same skip notice and
		// empty report as the unfiltered run (GH-915). Any other refused word
		// keeps the one refusal.
		if !profile.ValidName(only) && !flow.env.profiles.hasConfName(only) {
			return flow.env.badName("quota", only)
		}
		if !flow.env.exists(only) {
			flow.env.noProfile(only)
			return 1
		}
		names = []string{only}
	}
	// A conf this report cannot carry is named before the report is made: the
	// same skip line a listing gives (GH-915), on stderr in both modes, so
	// `--json` stdout stays JSON and the exit stays 0. Without it a configured
	// profile vanished from the machine-readable report in silence.
	loaded := (&configFlow{env: flow.env}).readProfilesParallel(names, false)
	for i, m := range loaded {
		if m.err != nil {
			say((&configFlow{env: flow.env}).skipNotice(names[i], m.err))
		}
	}
	// The core's stdin contract has no next step in it; the sentence is the
	// cli's to say. JSON keeps its machine shape either way.
	if len(names) == 0 && !asJSON {
		fmt.Println(noProfilesMsg)
		return 0
	}
	input := flow.quotaInputWith(names, loaded)
	return q.runReport(input, asJSON)
}

func (q quotaCLI) taskSpend(args []string) int {
	l := q.env
	if len(args) < 3 || len(args) > 4 || !wire.ValidTaskTag(args[2]) || strings.HasPrefix(args[2], "--") || (len(args) == 4 && args[3] != "--json") {
		l.err("usage: ccmorph quota spend --task ID [--json]")
		return 2
	}
	usd, err := quota.TaskSpendUSD(args[2])
	if err != nil {
		l.err(err.Error())
		return 1
	}
	if len(args) == 4 {
		if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"task": args[2], "spend_usd": usd}); err != nil {
			l.err(err.Error())
			return 1
		}
	} else {
		fmt.Println(strconv.FormatFloat(usd, 'f', -1, 64))
	}
	return 0
}

func (q quotaCLI) runReport(input string, asJSON bool) int {
	l := q.env
	flags := []string{}
	if asJSON {
		flags = append(flags, "--json")
	} else if isTTY(1) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" {
		flags = append(flags, "--color")
	}
	core := filepath.Join(l.libexec, "ccmorph-core")
	if exe, err := os.Executable(); err == nil && paths.SameFile(exe, core) {
		return quota.Main(flags, strings.NewReader(input), os.Stdout, os.Stderr)
	}
	cmd := exec.Command(core, append([]string{"quota"}, flags...)...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return runRC(cmd)
}

// quotaInput is the quota core's stdin for these profiles: one line each, the
// secret a read needs on stdin, never in argv.
func (flow *contextProjector) quotaInput(names []string) string {
	return flow.quotaInputWith(names, (&configFlow{env: flow.env}).readProfilesParallel(names, false))
}

func (flow *contextProjector) quotaInputWith(names []string, loaded []confMemo) string {
	var in strings.Builder
	row := func(f ...string) { in.WriteString(strings.Join(f, "\t") + "\n") }
	for i, m := range loaded {
		if m.err != nil {
			continue
		}
		n, f := names[i], m.fields
		dir := filepath.Join(flow.env.profileDirs, n)
		budget := f["monthly_budget_usd"]
		switch f["type"] {
		case "sub":
			row(n, "sub", dir, "")
		case "token":
			row(n, "token", dir, f["token"])
		case "provider":
			provider := f["provider"]
			driver := bridge.BridgeDriverForIn(flow.env.dir, provider)
			switch {
			case driver.QuotaCommand != "":
				row(n, provider, driver.QuotaCommand, "")
			case provider == "codex" || provider == "antigravity":
				if auth, ok := flow.authDirQuiet(n); ok {
					row(n, f["provider"], auth, "")
				} else {
					row(n, "gateway", "", budget)
				}
			default:
				row(n, "gateway", "", budget)
			}
		case "apikey":
			row(n, "gateway", f["base_url"], budget, f["api_key"])
		default:
			row(n, "gateway", "", budget)
		}
	}
	return in.String()
}

// authDirQuiet returns the profile's auth directory without printing errors.
// It rejects symlinks at the auth root or the profile directory.
func (flow *contextProjector) authDirQuiet(name string) (string, bool) {
	root := filepath.Join(flow.env.dir, "auth")
	dir := filepath.Join(root, name)
	for _, p := range []string{root, dir} {
		if paths.IsSymlink(p) {
			return "", false
		}
	}
	return dir, true
}

func runRC(cmd *exec.Cmd) int {
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 127
	}
	return 0
}
