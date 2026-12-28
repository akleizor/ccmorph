package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/cli/ops"
	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util/bridge"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

// context is `ccmorph models context <profile> <model> [tokens|auto]`.
func (flow *verbFlow) context(args []string) int {
	name, model := "", ""
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) > 1 {
		model = args[1]
	}
	if !flow.requireProfile(&name, "models context") {
		return 1
	}
	if model == "" || model == "-i" || model == "--interactive" {
		picked, ok := flow.pickValue("model", name)
		if !ok {
			return 1
		}
		model = picked
	}
	rest := []string{}
	if len(args) > 2 {
		rest = args[2:]
	}
	if len(rest) > 1 {
		flow.l.err("usage: " + usageLine("models context"))
		return 2
	}
	if !ctxwindow.ValidModel(model) {
		flow.l.err("context model id is invalid")
		return 1
	}
	if len(rest) > 0 {
		return setModelContext(flow.l, name, model, rest[0])
	}
	_, fields, err := ctxwindow.ReadConf(flow.l.conf(name))
	if err != nil {
		flow.l.err(err.Error())
		return 1
	}
	rec := ctxwindow.NewInputs(fields).Resolve(model)
	n, label, unprobed := rec.Window, windowLabel(rec), rec.Unprobed
	if n <= 0 {
		flow.l.err("no context window could be read for " + model)
		return 1
	}
	// A ceiling set by hand in the profile's env is the cap every model
	// launches under: launch keeps it instead of deriving the model window, so
	// it is the count this read answers, whatever the resolver found.
	f, _ := flow.l.readQuiet(name)
	if v, ok := envCeiling(f); ok {
		n, label, unprobed = v, "manual", false
	}
	// A model the route does not serve has nothing to discover, so the default
	// is all it could ever answer: it is named instead (#268). A pin set by
	// hand still reads back, and a route whose listing cannot be read keeps
	// answering.
	if label != "manual" && flow.l.runner().listingKnown(name, model) == 1 {
		flow.l.err(notServedAdvice(model, name, f["type"]))
		return 1
	}
	fmt.Println(contextAnswer(name, model, n, label, unprobed))
	return 0
}

func setModelContext(l *launcher, name, model, value string) int {
	err, ok := windowCall(l, "set context", name, func() error { return ctxwindow.SetContext(name, model, value) })
	if !ok {
		return 1
	}
	if err != nil {
		l.err(err.Error())
		return 1
	}
	delete(l.cache.confReads, name)
	delete(l.cache.storeReads, name)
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
	_, cols := termSize()
	for _, line := range warnLines(l.verbs().unlistedWarning(name, model, value), cols) {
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
func (flow *verbFlow) unlistedWarning(name, model, value string) string {
	if _, numeric := ctxwindow.ParseTokens(value); !numeric {
		return ""
	}
	f, err := flow.l.readProfile(name, func(string) {})
	if err != nil {
		return ops.SkipNotice(name, flow.repair(name, err))
	}
	if f["type"] == "provider" {
		_, merged, err := ctxwindow.ReadConf(flow.l.conf(name)) // carries the probe's record
		if err != nil {
			return ops.SkipNotice(name, flow.repair(name, err))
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
func (flow *verbFlow) contextUnlisted(name, want string, f map[string]string) bool {
	if f == nil || profile.Validate(name, f) != nil {
		return false
	}
	base := f["base_url"]
	if f["type"] == "apikey" {
		// Only an apikey profile's empty base means Anthropic's own; a token
		// profile carries no base to default.
		base, _ = nativeBase(base)
	}
	return ops.ContextServed(want, f["type"], base, f["model_map"], f["api_key"]) == ops.ServedNo
}

// quota is `ccmorph quota [profile] [--json]`. Each secret reaches the core on
// stdin, never in argv.
func (flow *verbFlow) quota(args []string) int {
	if len(args) >= 2 && args[0] == "spend" && args[1] == "--task" {
		return quotaTaskSpend(flow.l, args)
	}
	asJSON, only := false, ""
	for _, a := range args {
		switch {
		case a == "--json":
			asJSON = true
		case only != "":
			return flow.l.extraArg("quota", a)
		default:
			only = a
		}
	}
	names := flow.confNames()
	if only != "" {
		// A word the validator refuses that is exactly a conf on disk is the
		// skipped profile a listing names: it takes the same skip notice and
		// empty report as the unfiltered run (GH-915). Any other refused word
		// keeps the one refusal.
		if !profile.ValidName(only) && !flow.hasConfName(only) {
			return flow.badName("quota", only)
		}
		if !flow.l.exists(only) {
			flow.noProfile(only)
			return 1
		}
		names = []string{only}
	}
	// A conf this report cannot carry is named before the report is made: the
	// same skip line a listing gives (GH-915), on stderr in both modes, so
	// `--json` stdout stays JSON and the exit stays 0. Without it a configured
	// profile vanished from the machine-readable report in silence.
	loaded := flow.readProfilesParallel(names, false)
	for i, m := range loaded {
		if m.err != nil {
			say(flow.skipNotice(names[i], m.err))
		}
	}
	// The core's stdin contract has no next step in it; the sentence is the
	// cli's to say. JSON keeps its machine shape either way.
	if len(names) == 0 && !asJSON {
		fmt.Println(noProfilesMsg)
		return 0
	}
	input := flow.quotaInputWith(names, loaded)
	return runQuotaReport(flow.l, input, asJSON)
}

func quotaTaskSpend(l *launcher, args []string) int {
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

func runQuotaReport(l *launcher, input string, asJSON bool) int {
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
func (flow *verbFlow) quotaInput(names []string) string {
	return flow.quotaInputWith(names, flow.readProfilesParallel(names, false))
}

func (flow *verbFlow) quotaInputWith(names []string, loaded []confMemo) string {
	var in strings.Builder
	row := func(f ...string) { in.WriteString(strings.Join(f, "\t") + "\n") }
	for i, m := range loaded {
		if m.err != nil {
			continue
		}
		n, f := names[i], m.fields
		dir := filepath.Join(flow.l.profileDirs, n)
		budget := f["monthly_budget_usd"]
		switch f["type"] {
		case "sub":
			row(n, "sub", dir, "")
		case "token":
			row(n, "token", dir, f["token"])
		case "provider":
			provider := f["provider"]
			driver := bridge.BridgeDriverForIn(flow.l.dir, provider)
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

// authDirQuiet is `_ccm_provider_auth_dir 2>/dev/null`: no symlinked root or dir.
func (flow *verbFlow) authDirQuiet(name string) (string, bool) {
	root := filepath.Join(flow.l.dir, "auth")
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
