package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
)

const Usage = "ccmorph router [on|off|status|dispatch [--dry-run]|accept|report]"

// stdinIsTerminal reports whether the brief's reader is a person's terminal.
// A variable so a test can pin the terminal's answer without owning one.
var stdinIsTerminal = func(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && util.IsTerminal(int(f.Fd()))
}

// TaskHelp is `ccmorph router dispatch --help`: every flag stated with the
// effect it has, on a run and on --dry-run, because a flag that is parsed and
// then means nothing reads like a bug (GH-694).
const TaskHelp = `usage: ccmorph router dispatch [--dry-run] [flags] [brief] [-- claude flags]

The brief is the words, or stdin when there are none — never a terminal:
with neither, dispatch refuses and prints this usage. A word that starts
with - is read as a flag, so give such a brief on stdin. dispatch routes it,
runs it on the picked profile through ccmorph run and prints the worker's
stdout unchanged: its final answer, or the output format it was given. The
router's own notes go to stderr; the exit status is the worker's, 124 past
the deadline. With --dry-run it prints the pick it would make: no worker
runs, no route is reserved, and report counts nothing for the preview.

  --kind K      writing, search, x, mechanical, code, design, image_gen or vision; with --tier it skips classification
  --tier T      small, mid or top: the effort a task needs (low, medium or
                high); the effort follows the tier
  --profile P   route only on profile P, never another
  --model M     route only on served model M, never another
  --family F    restrict the shortlist to models of family F — a family is a
                model line like claude, gpt or gemini; when none qualifies
                dispatch fails naming F, --dry-run exits 3; refused
                when --profile and --model are both named
  --no-decider  never ask the decider: kind and tier come from the keyword
                rules, an unlabeled model is labeled by its name, and the
                finished answer is not scored (the caller judges it)
  --refresh     read quota live now instead of the stored snapshot, which is
                served up to 5 minutes old; a named --profile and --model too
  --effort E    run at effort E instead of the tier's
  --timeout S   kill the worker after S seconds, a retry included (default:
                router.json's timeout); the worker reads its end, in epoch
                seconds, from CCMORPH_DEADLINE
  --cwd DIR     run the worker in DIR (default: this directory)
  --id ID       name the run ID; once the real run's effect is known (merged,
                tests passed), ccmorph router accept ID pass|fail records it.
                It names real runs: a --dry-run preview reserves no route and
                ignores --id
  -- FLAGS      pass FLAGS to the worker's claude; --model, --effort, -p
                and a second -- belong to the dispatch and are refused there
A failed run is retried once, on the next profile, only when the account
refused it (quota or auth) before the worker ran any tool. A caller's CCMORPH_TASK tags the worker's spend.
  --dry-run     print the pick only: run nothing, reserve no route, and add
                no call, recent route or shadow route to router report
  --json        with --dry-run: the decision as JSON
  --explain     with --dry-run: print the shortlist and every dropped model
`

// Main is `ccmorph router ...`. stdin carries the prompt for dispatch when no
// words do, and the event for the hooks.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	verb := "status"
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	switch verb {
	case "on", "off":
		if len(args) > 0 {
			return refuse(stderr, args[0])
		}
		if err := SetEnabled(verb == "on"); err != nil {
			fmt.Fprintln(stderr, "ccmorph: router:", err)
			return 1
		}
		if verb == "on" {
			fmt.Fprintln(stdout, "Router on. New sessions route subagents; open sessions keep running as they started.")
			// Routing across no profiles is no routing at all (GH-1032): say
			// so where the promise was just made, and how to change it.
			if len(profileNames()) == 0 {
				fmt.Fprintln(stdout, "No profiles yet, so the router has nothing to route. Add one with ccmorph add.")
			}
		} else {
			fmt.Fprintln(stdout, "Router off. New sessions start without it.")
		}
		return 0
	case "status":
		if len(args) > 0 {
			return refuse(stderr, args[0])
		}
		return status(stdout, stderr)
	case "dispatch":
		return task(args, stdin, stdout, stderr)
	case "accept":
		return accept(args, stdout, stderr)
	case "report":
		return report(args, stdout, stderr)
	case "mcp":
		return MCPMain()
	case "hook":
		event := ""
		if len(args) > 0 {
			event = args[0]
		}
		switch event {
		case "pre":
			PreToolUse(stdin, stdout)
		case "post":
			PostToolUse(stdin, stdout)
		case "stop":
			SubagentStop(stdin, stdout)
		}
		return 0 // a hook never fails the tool call
	}
	return refuse(stderr, verb)
}

// refuse names the word the router did not expect, with its usage line, before
// anything runs: a typo must never act or pass as success (#784).
func refuse(stderr io.Writer, word string) int {
	if strings.HasPrefix(word, "-") {
		fmt.Fprintf(stderr, "ccmorph: router: unknown option '%s'\n", word)
	} else {
		fmt.Fprintf(stderr, "ccmorph: router: unexpected argument '%s'\n", word)
	}
	fmt.Fprintln(stderr, "usage: "+Usage)
	return 2
}

// needsValue refuses a flag given without its value, or with another flag in
// the value's place, naming the flag.
func needsValue(stderr io.Writer, flag string) int {
	fmt.Fprintf(stderr, "ccmorph: router: %s needs a value\n", flag)
	fmt.Fprintln(stderr, "usage: "+Usage)
	return 2
}

// needsValueNotOption refuses a value flag with another flag where its value
// belongs, naming both: the value flag that lost its value, and the option a
// caller probably mistyped (#784).
func needsValueNotOption(stderr io.Writer, flag, other string) int {
	fmt.Fprintf(stderr, "ccmorph: router: %s needs a value, not the option '%s'\n", flag, other)
	fmt.Fprintln(stderr, "usage: "+Usage)
	return 2
}

// A profile with no pace says which kind of none it is (GH-971): a
// subscription or budget the router paces has simply not been read yet, while
// every other class is never paced at all. The bare "no reading" read as a
// fault in either case.
const (
	notPaced        = "not quota-paced"
	awaitingReading = "no quota reading yet"
)

// noPace is the pace cell of a profile with no reading to print.
func noPace(p Profile) string {
	if p.Class == "subscription" || p.Class == "budget" {
		return awaitingReading
	}
	return notPaced
}

func status(stdout, stderr io.Writer) int {
	c, err := LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", ConfigPath()+":", err)
		return 1
	}
	state := "off"
	if c.Enabled {
		state = "on"
	}
	fmt.Fprintf(stdout, "Router %s (%s)\n", state, ConfigPath())
	ps, notes := Profiles(c, false, false, nil)
	now := nowSec()
	if len(ps) > 0 {
		fmt.Fprintf(stdout, "  %-12s %-12s %s\n", "profile", "class", "pace")
	}
	notPacedRow, awaitingRow := false, false
	for _, p := range ps {
		mark := ""
		switch {
		case p.Reserved:
			mark = " reserved"
		case !p.Enabled:
			mark = " disabled"
		case p.UnavailableUntil > now:
			mark = " unavailable"
		}
		pace := noPace(p)
		if len(p.Windows) > 0 {
			pace = fmt.Sprintf("slack %+.1f points", Slack(p, now, ""))
		} else {
			switch pace {
			case notPaced:
				notPacedRow = true
			case awaitingReading:
				awaitingRow = true
			}
		}
		fmt.Fprintf(stdout, "  %-12s %-12s %s%s\n", p.Name, p.Class, pace, mark)
	}
	if len(ps) > 0 {
		statusDecision(stdout, c, ps, now)
	}
	for _, n := range notes {
		fmt.Fprintln(stdout, "  note: "+n)
	}
	if len(ps) > 0 {
		statusLegend(stdout, notPacedRow, awaitingRow)
	}
	return 0
}

// statusDecision states the routing order and the first pick the selector makes
// for a stated preview, so the screen that asks a person to judge the toggle
// says what ON would do instead of teaching vocabulary alone (#1212). The
// preview is scoped on purpose: status has no task, and a real dispatch may
// carry a kind, tier, family or pin, so this says exactly what it answered.
// It asks no decider and writes nothing: labeler is read-only here.
func statusDecision(w io.Writer, c Config, ps []Profile, now float64) {
	task := Task{Kind: "writing", Tier: "mid"}
	pin := taskPin(c, task, Request{})
	labels := labeler(c, ps, nil, time.Time{}, true)
	route, err := selectTask(task, ps, labels, c.Kinds, now, pin)
	pick := "none — no matching profile"
	if err == nil {
		if shortlist := Choose(route.Options, c.Order); len(shortlist) > 0 {
			pick = shortlist[0].Profile
		}
	}
	word := "first pick now"
	if !c.Enabled {
		word = "first pick if enabled"
	}
	fmt.Fprintf(w, "  picks in order: configured model order → free → quota behind pace (largest positive slack first; unread subscriptions count here) → quota at or ahead of pace → per-call keys (including unread budgets); %s (writing/mid, no decider): %s\n", word, pick)
	// #1282: a preview that picks less than everything says which profiles it
	// left out and why, from the selector's own rejections — the eligibility
	// decision, not a second one. A profile that lost the sort is not skipped.
	// A profile with nothing saved gets the command that changes that, unless
	// the tier's model list would still block whatever it saves.
	served := map[string]bool{}
	for _, o := range route.Options {
		served[o.Profile] = true
	}
	for _, line := range skipReport(route.Skips, task, served, pin.Only == nil) {
		fmt.Fprintln(w, "  skipped: "+line)
	}
}

// skipReport phrases every profile the selector could not use for this task,
// one line each, in the order the selector scanned them: the actual
// eligibility decision in plain words (#1282). served names the profiles that
// did get an option, so a profile that merely lost the sort stays out; a miss
// passes none, and every skipped profile is named however many model drops
// the task carried. withFix endows a profile with nothing saved at all with
// the command that saves one; a refusal renders its step separately, as one
// Next line for the whole answer.
func skipReport(skips []Skip, task Task, served map[string]bool, withFix bool) []string {
	byName := map[string][]Skip{}
	var names []string
	for _, s := range skips {
		if served[s.Profile] {
			continue
		}
		if _, seen := byName[s.Profile]; !seen {
			names = append(names, s.Profile)
		}
		byName[s.Profile] = append(byName[s.Profile], s)
	}
	var out []string
	for _, n := range names {
		out = append(out, n+" — "+skipPhrase(n, byName[n], task, withFix))
	}
	return out
}

// skipPhrase states one skipped profile's reason, picking the one that
// actually left the profile with nothing: a whole-profile skip outranks every
// model line, and a caller's own pin outranks a tier the models miss.
func skipPhrase(name string, sks []Skip, task Task, withFix bool) string {
	first := func(kinds ...string) *Skip {
		for i, s := range sks {
			if slices.Contains(kinds, s.Kind) {
				return &sks[i]
			}
		}
		return nil
	}
	if s := first("reserved"); s != nil {
		return "reserved for your own sessions"
	}
	if s := first("disabled"); s != nil {
		return "disabled in router.json"
	}
	if s := first("unavailable"); s != nil {
		return "in a backoff after a recent failure"
	}
	if s := first("pin-profile"); s != nil {
		return "not the profile named by --profile " + s.Want
	}
	if s := first("no-model"); s != nil {
		if s.Override != "" {
			return "no model saved yet, and MODEL_WINDOW_PROFILE_CONF=" + s.Override +
				" stands in for this profile's own settings: add a model there"
		}
		if withFix {
			return "no model saved yet: ccmorph set " + name + " model -i"
		}
		return "no model saved yet"
	}
	if s := first("empty"); s != nil {
		return "no model to route"
	}
	if s := first("only"); s != nil {
		return fmt.Sprintf("its served models are off the %s tier's model list in router.json", task.Tier)
	}
	if s := first("family"); s != nil {
		return "none of its models is family " + s.Want
	}
	if s := first("pin-model"); s != nil {
		return "nothing it serves is the model you named"
	}
	if tiers := first("tier"); tiers != nil {
		var models []string
		seen := map[string]bool{}
		var got []string
		for _, s := range sks {
			if s.Kind != "tier" {
				continue
			}
			models = append(models, s.Model)
			if !seen[s.Tier] && s.Tier != "" {
				seen[s.Tier] = true
				got = append(got, s.Tier)
			}
		}
		want := tiers.Want
		if want == "" {
			want = task.Tier
		}
		if len(models) == 1 {
			return fmt.Sprintf("its model %s is a %s tier; this task wants %s", models[0], tiers.Tier, want)
		}
		return fmt.Sprintf("its %d models are %s tiers; this task wants %s", len(models), strings.Join(got, " and "), want)
	}
	if s := first("model"); s != nil {
		n, same := 0, true
		for _, x := range sks {
			if x.Kind != "model" {
				continue
			}
			n++
			if x.Reason != s.Reason {
				same = false
			}
		}
		if n == 1 {
			return "its model " + s.Model + " is " + s.Reason
		}
		if same {
			return fmt.Sprintf("all %d of its models are %s", n, s.Reason)
		}
		return "its models are all off routing; " + s.Model + " is " + s.Reason
	}
	if s := first("quota"); s != nil {
		return "its quota pool is used up"
	}
	if s := first("label", "capability", "modality", "order", "older"); s != nil {
		if s.Model != "" {
			return "its model " + s.Model + " is dropped: " + s.Reason
		}
		return s.Reason
	}
	return "nothing it serves fits"
}

// noFitLines is the human answer when nothing serves the task: the causes
// first, then every skipped profile with the reason the selector really used
// (#1282). It renders the decision the selector recorded and decides nothing
// of its own; the refusal's one next step is nextStep's, so the advice is
// weighed against every skip at once and printed exactly once.
func noFitLines(d Decision) []string {
	lines := []string{"No available model fits this task."}
	for _, l := range skipReport(d.Skips, d.Task, nil, false) {
		lines = append(lines, "  "+l)
	}
	return lines
}

// nextStep is the refusal's one final line: the single command, if any, that
// could change this answer (#1282). It weighs the whole recorded decision at
// once: a caller's own pin or the tier's model list blocks every profile, so
// it names that constraint rather than a picker that would end nothing;
// otherwise it prefers the profile a saved model would bring back, then a
// profile whose saved models are merely the wrong tier, tie-breaking by
// profile name; a MODEL_WINDOW_PROFILE_CONF that stands in for a profile's
// settings gets named instead of a command that would write a file the router
// is not reading, and a quota or backoff window is waited out, not re-saved.
// A miss it cannot repair — an excluded model, a disabled profile — ends with
// no command at all: a refusal may name causes it cannot cure, but it never
// pretends to.
func nextStep(d Decision) string {
	if d.PinModel != "" {
		return "--model " + d.PinModel +
			" fits none of these profiles: name a model one of them serves, or drop the flag"
	}
	if d.PinFamily != "" {
		return "--family " + d.PinFamily +
			" fits none of these profiles: name a family one of them serves, or drop the flag"
	}
	if d.PinOnly {
		return fmt.Sprintf("the %s tier's model list in %s allows none of what these profiles serve: widen it in router.json",
			d.Task.Tier, ConfigPath())
	}
	byName := map[string][]Skip{}
	var names []string
	for _, s := range d.Skips {
		if _, seen := byName[s.Profile]; !seen {
			names = append(names, s.Profile)
		}
		byName[s.Profile] = append(byName[s.Profile], s)
	}
	slices.Sort(names)
	missed := func(n, kind string) bool {
		for _, s := range byName[n] {
			if s.Kind == kind {
				return true
			}
		}
		return false
	}
	var save, tiered, override, waited string
	for _, n := range names {
		sks := byName[n]
		only := func(kinds ...string) bool {
			for _, s := range sks {
				if !slices.Contains(kinds, s.Kind) {
					return false
				}
			}
			return len(sks) > 0
		}
		switch {
		case missed(n, "no-model"):
			s := firstOf(sks, "no-model")
			switch {
			case s.Override != "":
				if override == "" {
					override = "MODEL_WINDOW_PROFILE_CONF=" + s.Override +
						" stands in for " + n + "'s own settings: add a model there"
				}
			case save == "":
				save = n
			}
		case only("tier"):
			if path := sks[0].Override; path != "" {
				if override == "" {
					override = fmt.Sprintf("MODEL_WINDOW_PROFILE_CONF=%s stands in for %s's own settings: add a %s-tier model there",
						path, n, d.Task.Tier)
				}
			} else if tiered == "" {
				tiered = tierStep(n, sks, d.Task)
			}
		case only("unavailable"), only("quota"):
			if waited == "" {
				waited = "wait for " + n + "'s quota or backoff window to reset; ccmorph router report times them"
			}
		case only("model"):
			backoff := true
			for _, s := range sks {
				if s.Reason != "in a backoff after a recent failure" {
					backoff = false
				}
			}
			if backoff && waited == "" {
				waited = "wait for " + n + "'s quota or backoff window to reset; ccmorph router report times them"
			}
		}
	}
	switch {
	case save != "":
		return "ccmorph set " + save + " model -i"
	case tiered != "":
		return tiered
	case override != "":
		return override
	case waited != "":
		return waited
	}
	return ""
}

func firstOf(sks []Skip, kind string) Skip {
	for _, s := range sks {
		if s.Kind == kind {
			return s
		}
	}
	return Skip{}
}

// tierStep words the tier repair: the profile's saved models are named with
// the tiers they are, and the picker is asked for one in the task's tier.
func tierStep(n string, sks []Skip, task Task) string {
	var models, tiers []string
	seen := map[string]bool{}
	want := task.Tier
	for _, s := range sks {
		models = append(models, s.Model)
		if s.Tier != "" && !seen[s.Tier] {
			seen[s.Tier] = true
			tiers = append(tiers, s.Tier)
		}
		if s.Want != "" {
			want = s.Want
		}
	}
	got := strings.Join(tiers, " and ")
	if len(models) == 1 {
		return fmt.Sprintf("%s's model %s is a %s tier: ccmorph set %s model -i to pick one for the %s tier",
			n, models[0], got, n, want)
	}
	return fmt.Sprintf("%s's %d models are %s tiers: ccmorph set %s model -i to pick one for the %s tier",
		n, len(models), got, n, want)
}

// statusLegend defines the words status's table prints, so the table reads
// without the source (GH-1032). A pace phrase is defined only when a row
// printed it: a table of API keys says nothing about a reading nobody waits for.
func statusLegend(w io.Writer, notPacedRow, awaitingRow bool) {
	fmt.Fprintln(w, "legend: class is free (no plan), subscription (a paid plan), budget (a")
	fmt.Fprintln(w, "  monthly cap) or api (a key billed per call). Slack in points is 100 times")
	fmt.Fprintln(w, "  the tightest quota or budget window's elapsed share minus its used share:")
	fmt.Fprintln(w, "  positive means it has used less than the window's elapsed share, so more")
	fmt.Fprintln(w, "  room; negative means it has used more, so less room.")
	fmt.Fprintln(w, "  The subscription furthest behind its pace has the largest positive slack.")
	fmt.Fprintln(w, "  A trailing reserved, disabled or unavailable means the router skips it:")
	fmt.Fprintln(w, "  reserved keeps it for you alone, disabled is off, unavailable is in a")
	fmt.Fprintln(w, "  backoff after a failure.")
	fmt.Fprintln(w, "  family is a model's line, like claude, gpt or gemini; tier is the effort")
	fmt.Fprintln(w, "  a task asks for — small, mid or top — matched to each model's tier,")
	fmt.Fprintln(w, "  never to a billing class or a profile.")
	fmt.Fprintln(w, "  After class and slack, lower estimated model cost breaks ties (free models")
	fmt.Fprintln(w, "  prefer the task's family first). Actual picks also depend on the task and")
	fmt.Fprintln(w, "  session.")
	if notPacedRow {
		fmt.Fprintln(w, "  not quota-paced: the class has no plan to pace.")
	}
	if awaitingRow {
		fmt.Fprintln(w, "  no quota reading yet: none has been fetched since the router was turned on.")
	}
}

func task(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var r Request
	var words []string
	asJSON, explain, dryRun, cwd := false, false, false, ""
	// The flags that take a value. Nothing, or another flag, in the value's
	// place is refused: --profile --dry-run would otherwise run for real (#784).
	values := map[string]*string{"--effort": &r.Effort, "--kind": &r.Kind, "--tier": &r.Tier,
		"--profile": &r.Profile, "--model": &r.Model, "--family": &r.Family, "--cwd": &cwd, "--id": &r.ID}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if dst, ok := values[a]; ok {
			if i+1 >= len(args) || args[i+1] == "--" {
				return needsValue(stderr, a)
			}
			if strings.HasPrefix(args[i+1], "-") {
				return needsValueNotOption(stderr, a, args[i+1])
			}
			i++
			*dst = args[i]
			continue
		}
		switch a {
		case "--": // the rest go to the worker's claude
			r.ClaudeArgs = args[i+1:]
			i = len(args)
			for _, f := range r.ClaudeArgs {
				k, _, _ := strings.Cut(f, "=")
				// A second -- would end claude's options and turn the router's -p and prompt into words.
				bundle := len(f) > 2 && f[0] == '-' && f[1] != '-' && strings.ContainsRune(f[1:], 'p')
				if f == "--" || bundle || slices.Contains([]string{"--model", "--effort", "-p", "--print"}, k) {
					fmt.Fprintln(stderr, "ccmorph: router: "+f+" belongs to the dispatch, not to the claude flags")
					return 2
				}
			}
		case "--timeout":
			if i+1 >= len(args) || args[i+1] == "--" {
				return needsValue(stderr, "--timeout")
			}
			arg := args[i+1]
			v, err := strconv.ParseFloat(arg, 64)
			// A flag where the number belongs is named as the option it is, not
			// swallowed as an invalid duration (#784). -1 still parses, so a
			// negative number keeps the invalid-value answer that names it.
			if err != nil && strings.HasPrefix(arg, "-") {
				return needsValueNotOption(stderr, "--timeout", arg)
			}
			if err != nil || !(v > 0) || math.IsInf(v, 0) {
				fmt.Fprintf(stderr, "ccmorph: router: --timeout has invalid value %q; it takes a positive number of seconds\n", arg)
				fmt.Fprintln(stderr, "usage: "+Usage)
				return 2
			}
			i++
			r.Timeout = v
		case "-h", "--help":
			fmt.Fprint(stdout, TaskHelp)
			return 0
		case "--dry-run": // pick only, run nothing
			dryRun = true
		case "--json":
			asJSON = true
		case "--explain":
			explain = true
		case "--no-decider":
			r.NoDecider = true
		case "--refresh":
			r.Refresh = true
		default:
			if strings.HasPrefix(a, "-") {
				return refuse(stderr, a)
			}
			words = append(words, a)
		}
	}
	// A brief with no words is on stdin — but never on a terminal: reading one
	// there waits for keys no one was asked to type, so dispatch looked hung
	// and Ctrl-C was the only answer (#971). And a brief that is words and
	// blank alike names no task: routing an empty one printed a real pick, as
	// if the question had been asked.
	r.Prompt = strings.Join(words, " ")
	if strings.TrimSpace(r.Prompt) == "" {
		if !stdinIsTerminal(stdin) {
			b, _ := io.ReadAll(stdin)
			r.Prompt = string(b)
		}
	}
	if strings.TrimSpace(r.Prompt) == "" {
		fmt.Fprintln(stderr, "ccmorph: router: dispatch needs a task: give it as words or on stdin")
		fmt.Fprintln(stderr, "usage: "+Usage)
		return 2
	}
	if r.Kind != "" && !slices.Contains(Kinds, r.Kind) || r.Tier != "" && Efforts[r.Tier] == "" {
		fmt.Fprintln(stderr, "ccmorph: router: --kind is one of", strings.Join(Kinds, ", "), "and --tier one of", strings.Join(Tiers, ", "))
		return 2
	}
	if !dryRun {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		// The worker's stdout is the caller's to parse, so the router's own words go to stderr.
		o := Dispatch(ctx, r, cwd)
		fmt.Fprint(stdout, o.Out)
		for _, h := range o.Hints {
			fmt.Fprintln(stderr, "ccmorph: router: "+h)
		}
		if o.Err != "" {
			fmt.Fprintln(stderr, "ccmorph: router: "+o.Err)
		}
		if o.Aborted {
			return 130
		}
		return o.Status
	}
	c, err := LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", err)
		return 1
	}
	d, err := Decide(c, r)
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", err)
		return 1
	}
	// A preview answers who-would-serve and nothing else (GH-1032 asked where
	// the route ID lives; #1265 answered where it must not appear): a pick is
	// not work, so it reserves no route, prints no accept line, and adds no
	// row for report to count. --id is still accepted, with no effect: there
	// is no run here for it to name, and accept settles only real runs.
	if asJSON {
		e := json.NewEncoder(stdout)
		e.SetIndent("", "  ")
		_ = e.Encode(d)
	} else {
		show(stdout, d, explain)
	}
	if d.Pick == nil {
		return 3
	}
	return 0
}

func show(w io.Writer, d Decision, explain bool) {
	if p := d.Pick; p != nil {
		fmt.Fprintf(w, "→ %s · %s · effort %s\n  %s / %s · %s · slack %.1f points\n", p.Profile, p.Model, p.Effort, d.Task.Kind, d.Task.Tier, p.Class, p.Slack)
	} else {
		// #1282: the old single line called every miss a family-and-tier
		// problem and named nothing; the causes come first, and a skipped
		// profile is never hidden behind the explain list's length cap.
		for _, l := range noFitLines(d) {
			fmt.Fprintln(w, l)
		}
	}
	for _, n := range d.Notes {
		fmt.Fprintln(w, "  note: "+n)
	}
	if explain || d.Pick == nil {
		for _, o := range d.Shortlist {
			fmt.Fprintf(w, "  %s · %s · slack %.1f · rank %d\n", o.Profile, o.Model, o.Slack, o.Rank)
		}
		for _, r := range d.Dropped[:min(12, len(d.Dropped))] {
			fmt.Fprintln(w, "  dropped: "+r)
		}
	}
	// #1282: causes first, then the one step that could change the answer,
	// last and alone — a reader who acts needs one command, not a menu.
	if d.Pick == nil {
		if nx := nextStep(d); nx != "" {
			fmt.Fprintln(w, "Next: "+nx)
		}
	}
}

// accept records whether a run's result held once its effect is known: a
// merged PR, a passing test run. That is the strongest evidence a route has,
// above the decider's read of the answer.
func accept(args []string, stdout, stderr io.Writer) int {
	by := ""
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--by":
			if i+1 >= len(args) || args[i+1] == "--" {
				return needsValue(stderr, a)
			}
			if strings.HasPrefix(args[i+1], "-") {
				return needsValueNotOption(stderr, a, args[i+1])
			}
			i++
			by = args[i]
		case strings.HasPrefix(a, "-"):
			return refuse(stderr, a)
		default:
			words = append(words, a)
		}
	}
	if len(words) != 2 || words[1] != "pass" && words[1] != "fail" {
		fmt.Fprintln(stderr, "usage: ccmorph router accept ID pass|fail [--by SIGNAL]")
		return 2
	}
	// All three fields every time: a second accept replaces the first whole,
	// so a new verdict never carries the old one's source.
	fields := Row{"accepted": words[1] == "pass", "accepted_at": nowSec(), "accepted_by": nil}
	if by != "" {
		fields["accepted_by"] = by
	}
	// The caller's id names every attempt of a retried run; the newest is the
	// one whose answer the caller got. Only accept reads caller_id: a hook's
	// tool or agent id never settles a dispatch row.
	id := words[0]
	found, err := ledgerRewrite(func(r Row) bool { return r["caller_id"] == id || r["id"] == id }, true, fields)
	if err != nil {
		fmt.Fprintf(stderr, "ccmorph: router: could not record %s: %v\n", id, err)
		return 1
	}
	if !found {
		// "the ledger" was named where no screen located it or listed it
		// (GH-1032): give the file and the command that prints its ids.
		fmt.Fprintf(stderr, "ccmorph: router: no route %s in the ledger (%s)\n", id, ledgerPath())
		fmt.Fprintln(stderr, "ccmorph: router: route ids are printed by ccmorph router report")
		return 1
	}
	fmt.Fprintf(stdout, "Route %s: accepted %s.\n", words[0], words[1])
	return 0
}

// report checks real traffic against the router's promises; non-zero when one fails.
func report(args []string, stdout, stderr io.Writer) int {
	since := "24h"
	for i := 0; i < len(args); i++ {
		if args[i] != "--since" {
			return refuse(stderr, args[i])
		}
		if i+1 >= len(args) || args[i+1] == "--" {
			return needsValue(stderr, "--since")
		}
		if strings.HasPrefix(args[i+1], "-") {
			return needsValueNotOption(stderr, "--since", args[i+1])
		}
		i++
		since = args[i]
	}
	m := sinceRe.FindStringSubmatch(since)
	if m == nil {
		fmt.Fprintln(stderr, "ccmorph: router: --since is a duration such as 24h, 30m or 7d")
		return 2
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	cut := nowSec() - n*map[string]float64{"h": 3600, "m": 60, "d": 86400}[m[2]]
	c, err := LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", err)
		return 1
	}
	ps, _ := Profiles(c, false, false, nil)
	var rows []Row
	calls := map[string]int{}
	ledgerRows := readRows(ledgerPath())
	for _, r := range ledgerRows {
		if ts, _ := r["ts"].(float64); ts >= cut {
			rows = append(rows, r)
			calls[fmt.Sprint(r["profile"])]++
		}
	}
	var slacks []float64
	var failures []string
	now := nowSec()
	// A missing or empty ledger has no traffic to check: a fresh router's
	// subscriptions have taken no calls because nothing ran yet, not because
	// routing starved them. Once the ledger holds any route, the no-calls
	// promise applies as before.
	haveLedgerData := len(ledgerRows) > 0
	fmt.Fprintln(stdout, "profile      calls slack (points)")
	for _, p := range ps {
		slack := noPace(p)
		if len(p.Windows) > 0 {
			slack = fmt.Sprintf("%.1f", Slack(p, now, ""))
		}
		fmt.Fprintf(stdout, "%-12s %5d %s\n", p.Name, calls[p.Name], slack)
		switch {
		case p.Reserved && calls[p.Name] > 0:
			failures = append(failures, "reserved profile "+p.Name+" took calls")
		case !p.Reserved && p.Enabled && p.Class == "subscription":
			if haveLedgerData && calls[p.Name] == 0 {
				failures = append(failures, "subscription "+p.Name+" took no calls")
			}
			if len(p.Windows) > 0 {
				slacks = append(slacks, Slack(p, now, ""))
			}
		}
	}
	if len(slacks) > 0 && slices.Max(slacks)-slices.Min(slacks) > 20 {
		failures = append(failures, "subscription slack spread exceeds 20 points")
	}
	finished, failed := 0, 0
	for _, r := range rows {
		lang, _ := r["lang"].(string)
		ranked := familyOrder(c.Kinds, fmt.Sprint(r["kind"]), lang)
		if r["tier"] == "top" && len(ranked) > 0 && !slices.Contains(ranked[:min(2, len(ranked))], fmt.Sprint(r["family"])) {
			failures = append(failures, fmt.Sprintf("top-tier route %v missed its kind's rank-1/2 family", r["id"]))
		}
		if r["outcome"] != nil {
			finished++
			if r["outcome"] != "completed" {
				failed++
			}
		}
	}
	if line := shadowSummary(rows); line != "" {
		fmt.Fprintln(stdout, line)
	}
	if failed*5 > finished {
		failures = append(failures, fmt.Sprintf("%d/%d finished routes failed (exceeds 20%%)", failed, finished))
	}
	seen, bad := 0, 0
	for _, r := range readRows(filepath.Join(routerDir(), "outcomes.jsonl")) {
		if ts, _ := r["ts"].(float64); r["event"] == "delegate" && ts >= cut {
			seen++
			if r["result"] != "ok" {
				bad++
			}
		}
	}
	if bad*5 > seen {
		failures = append(failures, fmt.Sprintf("%d/%d delegate calls returned an error or were aborted (exceeds 20%%)", bad, seen))
	}
	for _, f := range slices.Compact(failures) {
		fmt.Fprintln(stdout, "FAIL: "+f)
	}
	reportLegend(stdout)
	recentRoutes(stdout, rows)
	if len(failures) > 0 {
		return 1
	}
	return 0
}

// reportLegend defines report's columns and both ways a profile has no slack
// reading, so the table reads without the source (GH-1032).
func reportLegend(w io.Writer) {
	fmt.Fprintln(w, "legend: calls is the routes this profile took in the window; slack (points)")
	fmt.Fprintln(w, "  is 100 times the tightest quota or budget window's elapsed share minus its")
	fmt.Fprintln(w, "  used share: positive means it has used less than the elapsed share, so more")
	fmt.Fprintln(w, "  room; negative means it has used more, so less room. not quota-paced means")
	fmt.Fprintln(w, "  the class is never paced; no quota reading yet means none has been fetched")
	fmt.Fprintln(w, "  since the router was turned on.")
}

// recentRoutes names the newest routes, newest first, with the route ID
// accept takes and the verdict it recorded — the ledger and its IDs were on
// no screen before (GH-1032). Ten routes settle what was just run; the
// ledger's path is the rest.
func recentRoutes(w io.Writer, rows []Row) {
	sorted := slices.Clone(rows)
	slices.SortStableFunc(sorted, func(a, b Row) int {
		at, _ := a["ts"].(float64)
		bt, _ := b["ts"].(float64)
		switch {
		case at > bt:
			return -1
		case at < bt:
			return 1
		}
		return 0
	})
	fmt.Fprintln(w, "recent routes, newest first (the ids ccmorph router accept takes):")
	fmt.Fprintln(w, "  pass|fail records whether the run's effect held; --by SIGNAL names it.")
	if len(sorted) == 0 {
		fmt.Fprintln(w, "  none in this window")
	}
	for _, r := range sorted[:min(10, len(sorted))] {
		fmt.Fprintf(w, "  %s  %s/%s  %s/%s  %s\n", routeName(r), r["profile"], r["model"], r["kind"], r["tier"], acceptedWord(r))
	}
	fmt.Fprintln(w, "ledger: "+ledgerPath())
}

// routeName is the id accept takes: the caller's own --id when the row has
// one, else the route's own.
func routeName(r Row) string {
	if id, ok := r["caller_id"].(string); ok && id != "" {
		return id
	}
	return fmt.Sprint(r["id"])
}

// acceptedWord is what accept recorded for the route, or that none has.
func acceptedWord(r Row) string {
	word := "not accepted"
	if pass, ok := r["accepted"].(bool); ok {
		word = "accepted fail"
		if pass {
			word = "accepted pass"
		}
	}
	if by, ok := r["accepted_by"].(string); ok && by != "" {
		word += " (by " + by + ")"
	}
	return word
}
