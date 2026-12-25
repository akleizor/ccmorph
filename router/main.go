package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

const Usage = "ccmorph router [setup|on|off|set|status|dispatch|report]"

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

  --domain D      writing, search, mechanical, code, design or vision; with --tier it skips classification
  --lang L      use zh for Chinese writing benchmarks
  --tier T      small, mid or top; the effort follows the tier
  --profile P   route only on profile P, never another
  --model M     route only on served model M, never another
  --family F    restrict the shortlist to models of family F; when none
                qualifies dispatch fails naming F, --dry-run exits 3; refused
                when --profile and --model are both named
  --no-decider  never ask the decider or classifier: domain and tier default to
                code/mid unless given, unlabeled models take their structural
                family prefix with a neutral prior. With or without this flag, the
                finished answer is not scored (the caller judges it)
  --refresh     read quota live now instead of the stored snapshot, which is
                served up to 5 minutes old; a named --profile and --model too
  --effort E    run at effort E instead of the tier's
  --cwd DIR     run the worker in DIR (default: this directory)
  --id ID       name the run ID; once the real run's effect is known (merged,
                tests passed), ccmorph router report accept ID pass|fail records it.
                It names real runs: a --dry-run preview reserves no route and
                ignores --id
  --budget USD  override CCMORPH_BUDGET_USD (0 disables). Before each launch,
                compare local task spend (CCMORPH_TASK, otherwise --id) to USD.
                Requires a valid tag. Sets CCMORPH_BUDGET_REMAINING_USD;
                does not reserve funds or stop running or concurrent workers.
  --resume-on-transient  retry network, 429 and 5xx failures on the same route
                with exponential backoff. Resume the reported or supplied session;
                replay the brief only before tool use. Supports default output or
                --output-format json (optional --json-schema), and one of
                --session-id ID, --resume ID or -r ID. Incompatible with
                --continue/-c, --fork-session and --no-session-persistence.
  --max-retries N  additional transient attempts (default 2 with resume, 0 allowed)
  -- FLAGS      pass FLAGS to the worker's claude; --model, --effort, -p
                and a second -- belong to the dispatch and are refused there.
                Workers run with --strict-mcp-config and default both prompt
                cache TTLs to 5m via --settings; pass -- --mcp-config FILE or
                explicit TTL env keys in --settings to override
Exit 20: task budget exhausted (budget_exceeded on stderr). Exit 21: explicit
policy/model refusal. Exit 22: transient failure with resume enabled.
By default a failed run is retried once, first on the next profile at the same
tier and, when that tier has no eligible profile left, on another tier for the
same domain, only when the account refused it (quota or auth) before the worker
ran any tool. A caller's CCMORPH_TASK tags the worker's spend.
Dispatches run unbounded by default; an outer scheduler may set CCMORPH_DEADLINE (unix epoch seconds) or router.json's timeout.
  --dry-run     print the pick only: run nothing, reserve no route, and add
                no call or recent route to router report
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
	case "setup":
		return routerSetup(args, stdin, stdout, stderr)
	case "set":
		return routerSet(args, stdout, stderr)
	case "on", "off":
		on := verb == "on"
		if len(args) == 0 {
			if err := SetEnabled(on); err != nil {
				fmt.Fprintln(stderr, "ccmorph: router:", err)
				return 1
			}
			if on {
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
		}
		if strings.HasPrefix(args[0], "-") {
			return refuse(stderr, args[0])
		}
		if len(args) > 1 {
			return refuse(stderr, args[1])
		}
		name := args[0]
		if !knownRouterProfile(name) {
			fmt.Fprintf(stderr, "ccmorph: router: unknown profile '%s'\n", name)
			return 1
		}
		if err := SetProfileEnabled(name, on); err != nil {
			fmt.Fprintln(stderr, "ccmorph: router:", err)
			return 1
		}
		if on {
			fmt.Fprintf(stdout, "%s enabled for routing.\n", name)
		} else {
			fmt.Fprintf(stdout, "%s disabled for routing.\n", name)
		}
		return 0
	case "enable":
		fmt.Fprintln(stderr, "ccmorph: router: 'enable' was replaced by: ccmorph router on <profile>")
		return 2
	case "disable":
		fmt.Fprintln(stderr, "ccmorph: router: 'disable' was replaced by: ccmorph router off <profile>")
		return 2
	case "status":
		refresh := false
		for _, a := range args {
			if a == "--refresh" {
				refresh = true
				continue
			}
			return refuse(stderr, a)
		}
		return statusWith(stdout, stderr, refresh)
	case "_refresh":
		return runBackgroundRefresh()
	case "dispatch":
		return task(args, stdin, stdout, stderr)
	case "accept":
		fmt.Fprintln(stderr, "ccmorph: router: 'accept' moved to: ccmorph router report accept ID pass|fail [--by SIGNAL]")
		return 2
	case "report":
		if len(args) > 0 && args[0] == "accept" {
			return accept(args[1:], stdout, stderr)
		}
		return report(args, stdout, stderr)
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
		case "post-failure":
			PostToolUseFailure(stdin, stdout)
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
	return statusWith(stdout, stderr, false)
}

func formatAge(readAt, now float64) string {
	if readAt <= 0 || now < readAt {
		return ""
	}
	age := int64(now - readAt)
	var span string
	switch {
	case age < 60:
		span = fmt.Sprintf("%ds ago", age)
	case age < 3600:
		span = fmt.Sprintf("%dm ago", age/60)
	case age < 86400:
		span = fmt.Sprintf("%dh ago", age/3600)
	default:
		span = fmt.Sprintf("%dd ago", age/86400)
	}
	if float64(age) >= quotaTTL {
		return " (stale " + span + ")"
	}
	return " (" + span + ")"
}

func profileMark(reserved, enabled bool, authErr, probeErr string, unavailUntil, now float64) string {
	switch {
	case reserved:
		return " reserved"
	case !enabled:
		return " disabled"
	case authErr != "":
		return " auth-error"
	case probeErr != "" || unavailUntil > now:
		return " unavailable"
	}
	return ""
}

func statusWith(stdout, stderr io.Writer, refresh bool) int {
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
	// status never blocks unless --refresh is requested; stale paced profiles
	// trigger a detached background refresh.
	ps, notes := Profiles(c, refresh, !refresh, nil)
	now := nowSec()
	if len(ps) > 0 {
		fmt.Fprintf(stdout, "  %-14s %-12s %s\n", "profile", "class", "pace")
	}
	poolCount := map[string]int{}
	for _, p := range ps {
		if p.Conf != "" && p.Conf != p.Name {
			poolCount[p.Conf]++
		}
	}
	printedParent := map[string]bool{}
	notPacedRow, awaitingRow := false, false
	for _, p := range ps {
		isPoolRow := p.Conf != "" && p.Conf != p.Name
		if isPoolRow && !printedParent[p.Conf] {
			printedParent[p.Conf] = true
			base := c.Profiles[p.Conf]
			parentMark := profileMark(base.Reserved, !base.Disabled, p.AuthError, p.ProbeError, unavailableUntil(p.Conf), now)
			fmt.Fprintf(stdout, "  %-14s %-12s (%d pools)%s\n", p.Conf, p.Class, poolCount[p.Conf], parentMark)
		}
		mark := profileMark(p.Reserved, p.Enabled, p.AuthError, p.ProbeError, p.UnavailableUntil, now)
		pace := noPace(p)
		if r, lam, win, known := runwayOf(p, now, ""); known {
			pace = fmt.Sprintf("R %.2f (%s) · λ %.2f%s", r, win, lam, formatAge(p.QuotaReadAt, now))
		} else {
			switch pace {
			case notPaced:
				notPacedRow = true
			case awaitingReading:
				awaitingRow = true
			}
		}
		if isPoolRow {
			fmt.Fprintf(stdout, "    %-12s %-12s %s%s\n", p.Name, p.Class, pace, mark)
		} else {
			fmt.Fprintf(stdout, "  %-14s %-12s %s%s\n", p.Name, p.Class, pace, mark)
		}
	}
	if len(ps) > 0 {
		statusDecision(stdout, c, ps, now, refresh)
	}
	for _, n := range notes {
		fmt.Fprintln(stdout, "  note: "+n)
	}
	if len(ps) > 0 {
		statusLegend(stdout, notPacedRow, awaitingRow)
	}
	return 0
}

// formatOptionMetrics formats the scoring breakdown fields of one option
// without its profile/model prefix.
func formatOptionMetrics(o Option) string {
	lamStr := fmt.Sprintf("λ %.2f", o.Lambda)
	switch {
	case o.RunwayWindow != "":
		lamStr = fmt.Sprintf("λ %.2f (%s R %.2f)", o.Lambda, o.RunwayWindow, o.Runway)
	case o.Class == "free":
		lamStr = "λ 0.00 (free)"
	case o.Class == "api":
		lamStr = "λ 1.00 (api)"
	case o.QuotaUnknown:
		lamStr = fmt.Sprintf("λ %.2f (unread)", o.Lambda)
	}
	line := lamStr
	if o.BenchmarkMetric != "" {
		return line + " · " + o.Reason
	}
	if o.ExpectedCost > 0 {
		line += fmt.Sprintf(" · $%.3f + %.1f min · r %.2f × q %.2f · $%.3f/pass",
			o.CashCost, o.WaitMin, o.Reliability, o.Quality, o.ExpectedCost)
	} else {
		line += fmt.Sprintf(" · rank %d", o.Rank)
	}
	if o.TieReason != "" {
		line += " · " + o.TieReason
	}
	return line
}

// formatOptionLine prints one option's full scoring breakdown so every pick is
// transparent from --explain and status:
//
//	codex · gpt-6.1-terra · λ 0.00 (7d R 1.22) · $0.000 + 6.5 min · r 0.94 × q 0.67 · $0.520/pass · tie → runway
func formatOptionLine(o Option) string {
	return fmt.Sprintf("%s · %s · %s", o.RouterProfile(), o.Model, formatOptionMetrics(o))
}

// statusDecision states the routing order and the first pick the selector makes
// for a stated preview, so the screen that asks a person to judge the toggle
// says what ON would do instead of teaching vocabulary alone (#1212).
// It asks no decider and writes nothing: labeler is read-only here.
func statusDecision(w io.Writer, c Config, ps []Profile, now float64, refresh bool) {
	task := Task{Domain: "writing"}
	stats := loadBanditStats(readBanditRows(ledgerPath()))
	// Prefer the usual writing preview, then any task with a floor.
	index := loadBenchmarks(c, refresh)
	pin := index.taskPin(c, task, Request{})
	if index != nil && pin.floor == nil {
		var candidates []Task
		for _, domain := range Domains {
			if !IsTiered(domain) {
				candidates = append(candidates, Task{Domain: domain})
			}
		}
		for _, tier := range []string{"mid", "small", "top"} {
			for _, domain := range Domains {
				if IsTiered(domain) {
					candidates = append(candidates, Task{Domain: domain, Tier: tier})
				}
			}
		}
		for _, candidate := range candidates {
			if p := index.taskPin(c, candidate, Request{}); p.floor != nil {
				task, pin = candidate, p
				break
			}
		}
	}
	labels := labeler(c, ps, nil, time.Time{}, true)
	opts, _, err := Options(task, ps, labels, c.Domains, now, pin)
	pick := "none — no matching profile"
	if err == nil {
		pin.score(c, opts, task, stats)
		if shortlist := Choose(opts, c.Order); len(shortlist) > 0 {
			pick = formatOptionLine(shortlist[0])
		}
	}
	word := "first pick now"
	if !c.Enabled {
		word = "first pick if enabled"
	}
	if pin.floor != nil {
		fmt.Fprintf(w, "  %s\n  picks in order: configured model order → quota pace and class → lowest cost → highest score.\n  %s (%s, no decider): %s\n", pin.floor.description(), word, task.Label(), pick)
		return
	}
	fmt.Fprintf(w, "  picks in order: configured model order → lowest expected $/pass = (λ·price·tokens + time_value·(T+cold)) / (r·q); ties within max($0.01, 5%%) go to largest runway R, then family rank, then warm cache.\n  %s (writing, no decider): %s\n", word, pick)
}

// statusLegend defines the words status's table prints, so the table reads
// without the source (GH-1032). A pace phrase is defined only when a row
// printed it: a table of API keys says nothing about a reading nobody waits for.
func statusLegend(w io.Writer, notPacedRow, awaitingRow bool) {
	fmt.Fprintln(w, "legend: class is free (no plan), subscription (a paid plan), budget (a")
	fmt.Fprintln(w, "  monthly cap) or api (a key billed per call). Runway R is (1-used)/(1-elapsed)")
	fmt.Fprintln(w, "  for the tightest active window: R >= 1 means behind pace (λ = 0, free to")
	fmt.Fprintln(w, "  burn); R < 1 means ahead of pace (λ = clamp(1-R, 0, 1) share of list price).")
	fmt.Fprintln(w, "  Costs within max($0.01, 5%) tie and pick the largest runway R first,")
	fmt.Fprintln(w, "  spreading work across expiring subscriptions ahead of free gateways. Actual")
	fmt.Fprintln(w, "  picks also depend on the task and session.")
	fmt.Fprintln(w, "  A trailing reserved, disabled or unavailable means the router skips it:")
	fmt.Fprintln(w, "  reserved keeps it for you alone, disabled is off, unavailable is in a")
	fmt.Fprintln(w, "  backoff after a failure.")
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
	retries := "2"
	var retryFlag bool
	asJSON, explain, dryRun, cwd := false, false, false, ""
	// The flags that take a value. Nothing, or another flag, in the value's
	// place is refused: --profile --dry-run would otherwise run for real (#784).
	values := map[string]*string{"--effort": &r.Effort, "--domain": &r.Domain, "--lang": &r.Lang, "--tier": &r.Tier,
		"--profile": &r.Profile, "--model": &r.Model, "--family": &r.Family, "--cwd": &cwd, "--id": &r.ID, "--max-retries": &retries, "--budget": &r.BudgetUSD}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if dst, ok := values[a]; ok {
			retryFlag = retryFlag || a == "--max-retries"
			if i+1 >= len(args) || args[i+1] == "--" || a == "--budget" && args[i+1] == "" {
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
		case "-h", "--help":
			fmt.Fprint(stdout, TaskHelp)
			return 0
		case "--resume-on-transient":
			r.ResumeOnTransient = true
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
	if retryFlag && !r.ResumeOnTransient {
		fmt.Fprintln(stderr, "ccmorph: router: --max-retries requires --resume-on-transient")
		return 2
	}
	if r.ResumeOnTransient {
		n, err := strconv.Atoi(retries)
		if err != nil || n < 0 {
			fmt.Fprintln(stderr, "ccmorph: router: --max-retries needs a non-negative integer")
			return 2
		}
		r.MaxRetries = n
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
	if err := r.validateDomainTier(); err != nil {
		fmt.Fprintln(stderr, "ccmorph: router:", err)
		return 2
	}
	if !dryRun {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		// The worker's stdout is the caller's to parse, so the router's own words go to stderr.
		r.Progress = stderr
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
		fmt.Fprintf(w, "→ %s · %s · effort %s\n  %s · %s · %s\n",
			p.RouterProfile(), p.Model, p.Effort, d.Task.Label(), p.Class, formatOptionMetrics(*p))
	} else {
		fmt.Fprintln(w, "no available profile serves this task's family and tier")
	}
	for _, n := range d.Notes {
		fmt.Fprintln(w, "  note: "+n)
	}
	if explain || d.Pick == nil {
		for _, o := range d.Shortlist {
			fmt.Fprintln(w, "  "+formatOptionLine(o))
		}
		for _, r := range d.Dropped[:min(12, len(d.Dropped))] {
			fmt.Fprintln(w, "  dropped: "+r)
		}
	}
}

// accept records whether a run's result held once its effect is known: a
// merged PR, a passing test run. This is an audit record, not a ranking signal.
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
		fmt.Fprintln(stderr, "usage: ccmorph router report accept ID pass|fail [--by SIGNAL]")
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
	found, err := ledgerRewrite(id, func(r Row) bool { return r["caller_id"] == id || r["id"] == id }, true, fields)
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

// rowRouterProfile returns the router-facing profile ID for a ledger row using
// an already-loaded pool registry.
func rowRouterProfile(reg map[string]PoolRecord, r Row) string {
	if pool := rowPoolFrom(reg, r); pool != "" {
		return pool
	}
	return fmt.Sprint(r["profile"])
}

// report checks real traffic against the router's promises; non-zero when one fails.
func report(args []string, stdout, stderr io.Writer) int {
	since := "24h"
	refresh := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--refresh" {
			refresh = true
			continue
		}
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
	ps, _ := Profiles(c, refresh, !refresh, nil)
	reg := loadPoolRegistry()
	var rows []Row
	calls := map[string]int{}
	ledgerRows := readRows(ledgerPath())
	for _, r := range ledgerRows {
		if ts, _ := r["ts"].(float64); ts >= cut {
			rows = append(rows, r)
			calls[rowRouterProfile(reg, r)]++
		}
	}
	var failures []string
	now := nowSec()
	// A missing or empty ledger has no traffic to check: a fresh router's
	// subscriptions have taken no calls because nothing ran yet, not because
	// routing starved them. Once the ledger holds any route, the no-calls
	// promise applies to enabled subscriptions that have available runway.
	haveLedgerData := len(ledgerRows) > 0
	fmt.Fprintln(stdout, "profile      calls runway")
	for _, p := range ps {
		pace := noPace(p)
		r, lam, win, known := runwayOf(p, now, "")
		if known {
			pace = fmt.Sprintf("R %.2f (%s, λ %.2f)", r, win, lam)
		}
		fmt.Fprintf(stdout, "%-12s %5d %s\n", p.Name, calls[p.Name], pace)
		switch {
		case p.Reserved && calls[p.Name] > 0:
			failures = append(failures, "reserved profile "+p.Name+" took calls")
		case !p.Reserved && p.Enabled && p.Class == "subscription":
			// Only flag starvation when the subscription has quota behind pace
			// (R >= 1 or unread) and took zero calls while traffic ran.
			if haveLedgerData && calls[p.Name] == 0 && (!known || r >= 1.0) {
				failures = append(failures, "subscription "+p.Name+" took no calls")
			}
		}
	}
	// Group finished attempts by logical dispatch_id (falling back to each row's
	// own id for legacy rows and hook rows) so failover retries that succeed do
	// not inflate logical failure rate, while attempt totals remain visible.
	type dispatchStat struct {
		finished, completed bool
		attempts            int
	}
	byDispatch := map[string]*dispatchStat{}
	causeCounts := map[string]int{}
	totalAttempts, failedAttempts := 0, 0
	for _, r := range rows {
		if r["outcome"] == nil {
			continue
		}
		totalAttempts++
		if r["outcome"] != "completed" {
			failedAttempts++
			cause, _ := r["failure_cause"].(string)
			if cause == "" {
				cause, _ = r["failure"].(string)
			}
			if cause == "" {
				cause, _ = r["outcome"].(string)
			}
			if cause != "" {
				causeCounts[cause]++
			}
		}
		key, _ := r["dispatch_id"].(string)
		if key == "" {
			key, _ = r["id"].(string)
		}
		if key == "" {
			key = fmt.Sprintf("row-%d", totalAttempts)
		}
		st := byDispatch[key]
		if st == nil {
			st = &dispatchStat{}
			byDispatch[key] = st
		}
		st.finished = true
		st.attempts++
		if r["outcome"] == "completed" {
			st.completed = true
		}
	}
	finished, failed := 0, 0
	for _, st := range byDispatch {
		if st.finished {
			finished++
			if !st.completed {
				failed++
			}
		}
	}
	if failed*5 > finished {
		failures = append(failures, fmt.Sprintf("%d/%d finished routes failed (exceeds 20%%)", failed, finished))
	}
	seen, bad, preflightRejected := 0, 0, 0
	unroutedTotal, unroutedPinned := 0, 0
	pinSources := map[string]int{}
	for _, r := range readRows(filepath.Join(routerDir(), "outcomes.jsonl")) {
		ts, _ := r["ts"].(float64)
		if ts < cut {
			continue
		}
		switch r["event"] {
		case "delegate":
			seen++
			if r["result"] != "ok" {
				bad++
			}
		case "preflight_rejected":
			preflightRejected++
		case "unrouted":
			unroutedTotal++
			if r["reason"] == "pinned" {
				unroutedPinned++
				src, _ := r["pin_source"].(string)
				if src == "" {
					src = "unknown"
				}
				pinSources[src]++
			}
		}
	}
	if bad*5 > seen {
		failures = append(failures, fmt.Sprintf("%d/%d delegate calls returned an error or were aborted (exceeds 20%%)", bad, seen))
	}
	if totalAttempts > finished || preflightRejected > 0 {
		fmt.Fprintf(stdout, "dispatches: %d finished (%d passed, %d failed); attempts: %d (%d failed); preflight rejected: %d\n",
			finished, finished-failed, failed, totalAttempts, failedAttempts, preflightRejected)
	}
	if len(causeCounts) > 0 {
		fmt.Fprintf(stdout, "failure causes: %s\n", formatCountMap(causeCounts))
	}
	if unroutedTotal > 0 {
		other := unroutedTotal - unroutedPinned
		if unroutedPinned > 0 {
			fmt.Fprintf(stdout, "unrouted: %d (pinned: %d [%s]; other: %d)\n",
				unroutedTotal, unroutedPinned, formatCountMap(pinSources), other)
		} else {
			fmt.Fprintf(stdout, "unrouted: %d (pinned: 0; other: %d)\n", unroutedTotal, other)
		}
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

// formatCountMap formats a non-empty key->count map sorted by descending count
// then ascending key (e.g. "balance=3, auth=1").
func formatCountMap(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if m[a] != m[b] {
			return m[b] - m[a]
		}
		return strings.Compare(a, b)
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

// reportLegend defines report's columns and both ways a profile has no runway
// reading, so the table reads without the source (GH-1032).
func reportLegend(w io.Writer) {
	fmt.Fprintln(w, "legend: calls is the routes this profile took in the window; runway R is")
	fmt.Fprintln(w, "  (1-used)/(1-elapsed) for the tightest active quota or budget window")
	fmt.Fprintln(w, "  (R >= 1: behind pace, λ = 0; R < 1: ahead of pace, λ = clamp(1-R, 0, 1)).")
	fmt.Fprintln(w, "  not quota-paced means the class is never paced; no quota reading yet means")
	fmt.Fprintln(w, "  none has been fetched since the router was turned on.")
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
	fmt.Fprintln(w, "recent routes, newest first (the ids ccmorph router report accept takes):")
	fmt.Fprintln(w, "  pass|fail records whether the run's effect held; --by SIGNAL names it.")
	if len(sorted) == 0 {
		fmt.Fprintln(w, "  none in this window")
	}
	for _, r := range sorted[:min(10, len(sorted))] {
		domain, _ := r["domain"].(string)
		tier, _ := r["tier"].(string)
		fmt.Fprintf(w, "  %s  %s/%s  %s  %s\n", routeName(r), r["profile"], r["model"], (Task{Domain: domain, Tier: tier}).Label(), acceptedWord(r))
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
