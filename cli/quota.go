package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/akleizor/ccmorph/ctxwindow"
	"github.com/akleizor/ccmorph/profile"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
)

// context is `ccmorph context <profile> <model> [tokens|auto]`.
func (l *launcher) context(args []string) int {
	name, model := "", ""
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) > 1 {
		model = args[1]
	}
	if !l.requireProfile(&name, "context") {
		return 1
	}
	if model == "" || model == "-i" || model == "--interactive" {
		picked, ok := l.pickValue("model", name)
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
		l.err("usage: ccmorph context <profile> <model> [tokens|auto]")
		return 2
	}
	// One argv serves both forms (GH-561): the save appends the value's rest —
	// a fresh slice each time, since argv is sized to what it holds — and the
	// read runs it as it stands.
	argv := []string{"model-window", "--context", name, model}
	if len(rest) > 0 {
		cmd := exec.Command(filepath.Join(l.libexec, "ccmorph-core"), append(argv, rest...)...)
		cmd.Env = append(os.Environ(), "CCMORPH_STATE_DIR="+l.dir)
		cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
		cmd.Stdout = os.Stdout
		rc := runRC(cmd)
		// The save rewrites a conf that still carries its discovered record
		// inline, so the reads the warning makes must not be the memoized ones
		// (GH-561).
		delete(l.confReads, name)
		// The save is done; a model the route does not carry — its listing for a
		// gateway, the record its probe fills for a provider — is named after it
		// (#370), the way the read form names a model it cannot answer auto for
		// (#268). A listing that cannot be read says nothing, and the warning
		// never fails the save.
		if rc == 0 {
			_, cols := termSize()
			for _, line := range warnLines(l.unlistedWarning(name, model, rest[0]), cols) {
				fmt.Fprintln(os.Stderr, line)
			}
		}
		return rc
	}
	// The read answers the window the session will use, the record inspect's
	// window line reads (#372): legacy discovered state moves forward first, as
	// inspect does, and the shell's exported ceiling is dropped so the
	// profile's own state answers.
	l.migrateState()
	read := exec.Command(filepath.Join(l.libexec, "ccmorph-core"), argv...)
	read.Env = append(envDrop(os.Environ(), "CLAUDE_CODE_MAX_CONTEXT_TOKENS"), l.windowEnv(name)...)
	read.Stderr = os.Stderr
	out, err := read.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 127
	}
	w, unprobed, label, ok := util.WindowLabel(strings.TrimRight(string(out), "\n"))
	n, perr := strconv.ParseInt(w, 10, 64)
	if !ok || perr != nil || n <= 0 {
		l.err("no context window could be read for " + model)
		return 1
	}
	// A ceiling set by hand in the profile's env is the cap every model
	// launches under: launch keeps it instead of deriving the model window, so
	// it is the count this read answers, whatever the resolver found.
	f, _ := l.readQuiet(name)
	if v, ok := envCeiling(f); ok {
		n, label, unprobed = v, "manual", false
	}
	// A model the route does not serve has nothing to discover, so the default
	// is all it could ever answer: it is named instead (#268). A pin set by
	// hand still reads back, and a route whose listing cannot be read keeps
	// answering.
	if label != "manual" && l.listingKnown(name, model) == 1 {
		l.err(notServedAdvice(model, name, f["type"]))
		return 1
	}
	fmt.Println(contextAnswer(name, model, n, label, unprobed))
	return 0
}

// envCeiling is the profile's hand-set env.CLAUDE_CODE_MAX_CONTEXT_TOKENS read
// the way launch (contextEnv's engineInt) and Claude Code read it: the cap a
// launch keeps instead of deriving the model window, so the count the session
// runs at (#372). false when the key is absent or not a positive count.
func envCeiling(f map[string]string) (int64, bool) {
	v, ok := f["env.CLAUDE_CODE_MAX_CONTEXT_TOKENS"]
	if !ok {
		return 0, false
	}
	return util.EngineInt(v)
}

// contextAnswer is the read form's one line (#372): the count the session will
// use, in tokens, and where it came from — the words the issue asks the answer
// to choose from, so a line copied out of the terminal is clear on its own.
func contextAnswer(name, model string, n int64, label string, unprobed bool) string {
	provenance := "found by ccmorph"
	switch {
	case label == "manual":
		provenance = "set by hand"
	case unprobed:
		provenance = "left at Claude Code's default"
	case label == "catalogue-estimate":
		provenance = "estimated from the model catalogue"
	}
	return name + ": " + model + " context " + ctxwindow.Commas(n) + " tokens · " + provenance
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
func (l *launcher) unlistedWarning(name, model, value string) string {
	if _, numeric := ctxwindow.ParseTokens(value); !numeric {
		return ""
	}
	f, err := l.readProfile(name, func(string) {})
	if err != nil {
		return util.SkipNotice(name, l.repair(name, err))
	}
	if f["type"] == "provider" {
		_, merged, err := ctxwindow.ReadConf(l.conf(name)) // carries the probe's record
		if err != nil {
			return util.SkipNotice(name, l.repair(name, err))
		}
		if ctxwindow.RouteKnown(merged, model) {
			return ""
		}
		return unlistedWarningText(model, name, "provider")
	}
	if !l.contextUnlisted(name, model, f) {
		return ""
	}
	return unlistedWarningText(model, name, f["type"])
}

// contextUnlisted is whether the route's own listing — the one `ccmorph models`
// prints — does not carry want (#370). It asks with the id as spelled, so a
// model the map rewrites still counts through its target; util.ModelServed
// keeps judging the target, because that is what a session runs. A key with no
// Base URL talks to api.anthropic.com, the listing `ccmorph models` reads
// there — not the launch check that calls every claude-* id served.
func (l *launcher) contextUnlisted(name, want string, f map[string]string) bool {
	if f == nil || profile.Validate(name, f) != nil {
		return false
	}
	base := f["base_url"]
	if f["type"] == "apikey" {
		// Only an apikey profile's empty base means Anthropic's own; a token
		// profile carries no base to default.
		base, _ = nativeBase(base)
	}
	return util.ContextServed(want, f["type"], base, f["model_map"], f["api_key"]) == util.ServedNo
}

// notServedAdvice is the read form's refusal (#268): the model has no size to
// answer because the route does not carry it, so the sentence names the command
// that lists what the route does carry.
func notServedAdvice(model, name, typ string) string {
	return model + " is not served by " + name + ". Run: " + listingAdvice(name, typ)
}

// listingAdvice names the command that answers what a profile's route carries
// (#449). `ccmorph models` refuses a sub or token profile, and so does
// `ccmorph probe` (#390): their model is chosen through set's picker.
// A provider's listing is not readable with the profile's own credentials, so
// its probe — which records what the route serves — is the command that answers.
// noModelList's advice line reads it too (#562), so this policy lives here alone.
func listingAdvice(name, typ string) string {
	switch typ {
	case "provider":
		return "ccmorph probe " + name
	case "sub", "token":
		return "ccmorph set " + name + " model -i"
	}
	return "ccmorph models " + name
}

// unlistedWarningText is the sentence itself. A provider's listing is not
// readable with the profile's own credentials, so its advice is the probe that
// records what the route serves.
func unlistedWarningText(model, name, typ string) string {
	return "'" + model + "' is not listed by " + name + "; the limit is saved for when it appears. Check the listing with: " + listingAdvice(name, typ)
}

// warnLines is a warning as it prints at width columns: prefixed and wrapped on
// word boundaries, the way help pages wrap (#364), so a terminal never cuts
// inside a word (#370). An empty message prints nothing.
func warnLines(msg string, width int) []string {
	if msg == "" {
		return nil
	}
	return wrapWords("ccmorph: warning: "+msg, width)
}

// quota is `ccmorph quota [profile] [--json]`. Each secret reaches the core on
// stdin, never in argv.
func (l *launcher) quota(args []string) int {
	asJSON, only := false, ""
	for _, a := range args {
		switch {
		case a == "--json":
			asJSON = true
		case only != "":
			return l.extraArg("quota", a)
		default:
			only = a
		}
	}
	names := l.confNames()
	if only != "" {
		// A word the validator refuses that is exactly a conf on disk is the
		// skipped profile a listing names: it takes the same skip notice and
		// empty report as the unfiltered run (GH-915). Any other refused word
		// keeps the one refusal.
		if !profile.ValidName(only) && !l.hasConfName(only) {
			return l.badName("quota", only)
		}
		if !l.exists(only) {
			l.noProfile(only)
			return 1
		}
		names = []string{only}
	}
	// The core's stdin contract has no next step in it; the sentence is the
	// cli's to say. JSON keeps its machine shape either way.
	if len(names) == 0 && !asJSON {
		fmt.Println(noProfilesMsg)
		return 0
	}
	// The wait this report stands in starts here, before the core sees a line:
	// reading a profile's conf spends its credential too, and a keychain item
	// that answers in thirty seconds is the same hang the cold probes were
	// (#1215). So the launcher names the work over the conf as it lies on
	// disk — a keychain:<ref> already says a credential is held — using the
	// core's own counting rule, and passes --announced so the core says it
	// once, not twice. A conf that drops out below (its credential refused,
	// its schema refused) prints its skip notice right after this line: the
	// count is of what this run was about to ask, read as early as the truth
	// about it goes.
	announced := false
	if !asJSON {
		asked, seen := 0, false
		for _, n := range names {
			f, ok := l.quotaRawConf(n)
			if !ok {
				continue
			}
			seen = true
			if f["type"] == "apikey" && quota.ProbeEligible(f["base_url"], f["api_key"]) {
				asked++
			}
		}
		if seen {
			fmt.Fprintln(os.Stderr, quota.CheckingNotice(asked))
			announced = true
		}
	}
	// A conf this report cannot carry is named before the report is made: the
	// same skip line a listing gives (GH-915), on stderr in both modes, so
	// `--json` stdout stays JSON and the exit stays 0. Without it a configured
	// profile vanished from the machine-readable report in silence.
	for _, n := range names {
		if _, err := l.readProfile(n, func(string) {}); err != nil {
			say(l.skipNotice(n, err))
		}
	}
	input := l.quotaInput(names)
	flags := []string{}
	if asJSON {
		flags = append(flags, "--json")
	} else if isTTY(1) && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" {
		flags = append(flags, "--color")
	}
	if announced {
		flags = append(flags, "--announced")
	}
	cmd := exec.Command(filepath.Join(l.libexec, "ccmorph-core"), append([]string{"quota"}, flags...)...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return runRC(cmd)
}

// quotaRawConf is the announcement's read: the conf's fields as they lie on
// disk, with no credential resolved. It answers only the shape the counting
// rule asks — a type, a base URL, and whether a credential is held (a
// keychain:<ref> is one; what the keychain takes to answer it is the wait the
// announcement exists for). The gates mirror the reader's own first steps, so
// a name or file the report cannot carry is not counted: profile.ValidName,
// and l.exists' spelling of a regular conf, and a conf that parses.
func (l *launcher) quotaRawConf(name string) (map[string]string, bool) {
	if !profile.ValidName(name) || !l.exists(name) {
		return nil, false
	}
	data, err := os.ReadFile(l.conf(name))
	if err != nil {
		return nil, false
	}
	f := map[string]string{}
	if err := profile.ParseConf(name, string(data), func(k, v string) error {
		f[k] = v
		return nil
	}); err != nil {
		return nil, false
	}
	return f, true
}

// quotaInput is the quota core's stdin for these profiles: one line each, the
// secret a read needs on stdin, never in argv.
func (l *launcher) quotaInput(names []string) string {
	var in strings.Builder
	row := func(f ...string) { in.WriteString(strings.Join(f, "\t") + "\n") }
	for _, n := range names {
		f, ok := l.readQuiet(n)
		if !ok {
			continue
		}
		dir := filepath.Join(l.profileDirs, n)
		budget := f["monthly_budget_usd"]
		switch f["type"] {
		case "sub":
			row(n, "sub", dir, "")
		case "token":
			row(n, "token", dir, f["token"])
		case "provider":
			if auth, ok := l.authDirQuiet(n); ok && (f["provider"] == "codex" || f["provider"] == "antigravity") {
				row(n, f["provider"], auth, "")
			} else {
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
func (l *launcher) authDirQuiet(name string) (string, bool) {
	root := filepath.Join(l.dir, "auth")
	dir := filepath.Join(root, name)
	for _, p := range []string{root, dir} {
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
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
