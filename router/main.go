package router

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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
An unpinned preflight failure can retry twice, first at the same tier, then
at a lower tier for the same domain. A pinned pair never switches routes. A caller's CCMORPH_TASK tags the worker's spend.
Dispatches run unbounded by default; an outer scheduler may set CCMORPH_DEADLINE (unix epoch seconds) or router.json's timeout.
  --dry-run     print the pick only: run nothing, reserve no route, and add
                no call or recent route to router report
  --json        with --dry-run: the decision as JSON
  --explain     with --dry-run: print the shortlist and every dropped model
`

var (
	retiredVerbs = map[string]string{
		"enable":  "'enable' was replaced by: ccmorph router on <profile>",
		"disable": "'disable' was replaced by: ccmorph router off <profile>",
		"accept":  "'accept' moved to: ccmorph router report accept ID pass|fail [--by SIGNAL]",
	}
	hookHandlers = map[string]func(io.Reader, io.Writer){
		"pre": PreToolUse, "post": PostToolUse, "post-failure": PostToolUseFailure, "stop": SubagentStop,
	}
)

// Main is `ccmorph router ...`. stdin carries the prompt for dispatch when no
// words do, and the event for the hooks.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	verb := "status"
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	if msg, ok := retiredVerbs[verb]; ok {
		return errf(stderr, 2, "%s", msg)
	}
	switch verb {
	case "setup":
		return routerSetup(args, stdin, stdout, stderr)
	case "set":
		return routerSet(args, stdout, stderr)
	case "on", "off":
		return routerToggle(verb == "on", args, stdout, stderr)
	case "status":
		var refresh bool
		if _, _, _, code := parseFlags(args, stdout, stderr, flagSpec{bools: map[string]*bool{"--refresh": &refresh}}); code != 0 {
			return max(0, code)
		}
		return statusWith(stdout, stderr, refresh)
	case "_refresh":
		return runBackgroundRefresh()
	case "dispatch":
		return task(args, stdin, stdout, stderr)
	case "report":
		if len(args) > 0 && args[0] == "accept" {
			return accept(args[1:], stdout, stderr)
		}
		return report(args, stdout, stderr)
	case "hook":
		if len(args) > 0 {
			if fn := hookHandlers[args[0]]; fn != nil {
				fn(stdin, stdout)
			}
		}
		return 0 // a hook never fails the tool call
	}
	return refuse(stderr, verb)
}

func routerToggle(on bool, args []string, stdout, stderr io.Writer) int {
	pos, _, _, code := parseFlags(args, stdout, stderr, flagSpec{pos: 1})
	if code != 0 {
		return max(0, code)
	}
	if len(pos) == 0 {
		if err := SetEnabled(on); err != nil {
			return fail(stderr, err)
		}
		if !on {
			fmt.Fprintln(stdout, "Router off. New sessions start without it.")
			return 0
		}
		fmt.Fprintln(stdout, "Router on. New sessions route subagents; open sessions keep running as they started.")
		// Routing across no profiles is no routing at all (GH-1032).
		if len(profileNames()) == 0 {
			fmt.Fprintln(stdout, "No profiles yet, so the router has nothing to route. Add one with ccmorph add.")
		}
		return 0
	}
	name := pos[0]
	if !knownRouterProfile(name) {
		return errf(stderr, 1, "unknown profile '%s'", name)
	}
	if err := SetProfileEnabled(name, on); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "%s %s for routing.\n", name, pickStr(on, "enabled", "disabled"))
	return 0
}

func fail(w io.Writer, msg ...any) int {
	fmt.Fprintln(w, append([]any{"ccmorph: router:"}, msg...)...)
	return 1
}

func errf(w io.Writer, code int, format string, args ...any) int {
	fmt.Fprintf(w, "ccmorph: router: "+format+"\n", args...)
	return code
}

func usageErr(w io.Writer, format string, args ...any) int {
	errf(w, 2, format, args...)
	fmt.Fprintln(w, "usage: "+Usage)
	return 2
}

// refuse names an unexpected word with the usage line before acting (#784).
func refuse(stderr io.Writer, word string) int {
	kind := pickStr(strings.HasPrefix(word, "-"), "unknown option", "unexpected argument")
	return usageErr(stderr, "%s '%s'", kind, word)
}

func pickStr(cond bool, yes, no string) string {
	if cond {
		return yes
	}
	return no
}

// flagSpec describes a subcommand's CLI flags for parseFlags.
type flagSpec struct {
	vals    map[string]*string
	parse   map[string]func(string) int
	bools   map[string]*bool
	actions map[string]func()
	help    string
	noDash  bool   // reject "--" as a flag value
	noEmpty string // single flag that rejects "" as a value
	pos     int    // 0: none, 1: at most one, 2: any
	splitDD bool   // stop at "--" and return trailing args as rest
}

// parseFlags parses args against spec; code -1 means help was printed (exit 0).
func parseFlags(args []string, stdout, stderr io.Writer, spec flagSpec) (words, rest []string, seen map[string]bool, code int) {
	seen = map[string]bool{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if spec.splitDD && a == "--" {
			return words, args[i+1:], seen, 0
		}
		if spec.help != "" && (a == "-h" || a == "--help") {
			fmt.Fprint(stdout, spec.help)
			return nil, nil, seen, -1
		}
		if dst, isVal := spec.vals[a]; isVal || spec.parse[a] != nil {
			if i+1 >= len(args) || spec.noDash && args[i+1] == "--" || a == spec.noEmpty && args[i+1] == "" {
				return nil, nil, seen, usageErr(stderr, "%s needs a value", a)
			}
			if strings.HasPrefix(args[i+1], "-") {
				return nil, nil, seen, usageErr(stderr, "%s needs a value, not the option '%s'", a, args[i+1])
			}
			i++
			if isVal {
				*dst = args[i]
			} else if code := spec.parse[a](args[i]); code != 0 {
				return nil, nil, seen, code
			}
			seen[a] = true
			continue
		}
		if dst, ok := spec.bools[a]; ok {
			*dst, seen[a] = true, true
			continue
		}
		if fn, ok := spec.actions[a]; ok {
			fn()
			seen[a] = true
			continue
		}
		if strings.HasPrefix(a, "-") || spec.pos == 0 || spec.pos == 1 && len(words) > 0 {
			return nil, nil, seen, refuse(stderr, a)
		}
		words = append(words, a)
	}
	return words, nil, seen, 0
}

func loadRouterState(stderr io.Writer, refresh, withPath bool) (Config, []Profile, []string, float64, bool) {
	c, err := LoadConfig()
	if err != nil {
		msg := err.Error()
		if withPath {
			msg = ConfigPath() + ": " + msg
		}
		fail(stderr, msg)
		return Config{}, nil, nil, 0, false
	}
	ps, notes := Profiles(c, refresh, !refresh, nil)
	return c, ps, notes, nowSec(), true
}

func status(stdout, stderr io.Writer) int { return statusWith(stdout, stderr, false) }

const (
	notPaced        = "not quota-paced"
	awaitingReading = "no quota reading yet"
)

func paceText(p Profile, now float64, withAge bool) string {
	if r, lam, win, known := runwayOf(p, now, ""); known {
		if withAge {
			return fmt.Sprintf("R %.2f (%s) · λ %.2f%s", r, win, lam, formatAge(p.QuotaReadAt, now))
		}
		return fmt.Sprintf("R %.2f (%s, λ %.2f)", r, win, lam)
	}
	return pickStr(p.Class == "subscription" || p.Class == "budget", awaitingReading, notPaced)
}

func formatAge(readAt, now float64) string {
	if readAt <= 0 || now < readAt {
		return ""
	}
	age := int64(now - readAt)
	unit, div := "d", int64(86400)
	switch {
	case age < 60:
		unit, div = "s", 1
	case age < 3600:
		unit, div = "m", 60
	case age < 86400:
		unit, div = "h", 3600
	}
	return fmt.Sprintf(" (%s%d%s ago)", pickStr(float64(age) >= quotaTTL, "stale ", ""), age/div, unit)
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
	// status never blocks unless --refresh is requested; stale paced profiles
	// trigger a detached background refresh.
	c, ps, notes, now, ok := loadRouterState(stderr, refresh, true)
	if !ok {
		return 1
	}
	fmt.Fprintf(stdout, "Router %s (%s)\n", pickStr(c.Enabled, "on", "off"), ConfigPath())
	if len(ps) > 0 {
		fmt.Fprintf(stdout, "  %-14s %-12s %s\n", "profile", "class", "pace")
	}
	poolCount := map[string]int{}
	for _, p := range ps {
		if p.ConfName() != p.Name {
			poolCount[p.ConfName()]++
		}
	}
	printedParent := map[string]bool{}
	notPacedRow, awaitingRow := false, false
	for _, p := range ps {
		conf := p.ConfName()
		isPoolRow := conf != p.Name
		if isPoolRow && !printedParent[conf] {
			printedParent[conf] = true
			base := c.Profiles[conf]
			parentMark := profileMark(base.Reserved, !base.Disabled, p.AuthError, p.ProbeError, unavailableUntil(conf), now)
			fmt.Fprintf(stdout, "  %-14s %-12s (%d pools)%s\n", conf, p.Class, poolCount[conf], parentMark)
		}
		pace := paceText(p, now, true)
		notPacedRow = notPacedRow || pace == notPaced
		awaitingRow = awaitingRow || pace == awaitingReading
		mark := profileMark(p.Reserved, p.Enabled, p.AuthError, p.ProbeError, p.UnavailableUntil, now)
		fmt.Fprintf(stdout, pickStr(isPoolRow, "    %-12s %-12s %s%s\n", "  %-14s %-12s %s%s\n"), p.Name, p.Class, pace, mark)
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
	line := fmt.Sprintf("λ %.2f", o.Lambda)
	switch {
	case o.RunwayWindow != "":
		line = fmt.Sprintf("λ %.2f (%s R %.2f)", o.Lambda, o.RunwayWindow, o.Runway)
	case o.Class == "free":
		line = "λ 0.00 (free)"
	case o.Class == "api":
		line = "λ 1.00 (api)"
	case o.QuotaUnknown:
		line = fmt.Sprintf("λ %.2f (unread)", o.Lambda)
	}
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
// transparent from --explain and status.
func formatOptionLine(o Option) string {
	return fmt.Sprintf("%s · %s · %s", o.RouterProfile(), o.Model, formatOptionMetrics(o))
}

// statusDecision states the routing order and the first pick the selector makes
// for a stated preview, so the screen that asks a person to judge the toggle
// says what ON would do instead of teaching vocabulary alone (#1212).
// It asks no decider and writes nothing: labeler is read-only here.
func statusDecision(w io.Writer, c Config, ps []Profile, now float64, refresh bool) {
	task := Task{Domain: "writing"}
	stats := banditStatsFor(ledgerPath())
	// Prefer the usual writing preview, then any task with a floor.
	index := loadBenchmarks(c, refresh)
	pin := index.taskPin(c, task, Request{})
	if index != nil && pin.floor == nil {
	outer:
		for _, tier := range []string{"", "mid", "small", "top"} {
			for _, domain := range Domains {
				if (tier == "") == IsTiered(domain) {
					continue
				}
				candidate := Task{Domain: domain, Tier: tier}
				if p := index.taskPin(c, candidate, Request{}); p.floor != nil {
					task, pin = candidate, p
					break outer
				}
			}
		}
	}
	opts, _, err := Options(task, ps, labeler(c, ps, nil, time.Time{}, true), c.Domains, now, pin)
	pick := "none — no matching profile"
	if err == nil {
		if shortlist := rankCandidates(task, opts, c, pin, stats); len(shortlist) > 0 {
			pick = formatOptionLine(shortlist[0])
		}
	}
	word := pickStr(c.Enabled, "first pick now", "first pick if enabled")
	order := "configured model order → lowest expected $/pass = (λ·price·tokens + time_value·(T+cold)) / (r·q); ties within max($0.01, 5%) go to largest runway R, then family rank, then warm cache."
	if pin.floor != nil {
		fmt.Fprintf(w, "  %s\n", pin.floor.description())
		order = "configured model order → quota pace and class → lowest cost → highest score."
	}
	fmt.Fprintf(w, "  picks in order: %s\n  %s (%s, no decider): %s\n", order, word, task.Label(), pick)
}

// statusLegend defines the words status's table prints, so the table reads
// without the source (GH-1032). A pace phrase is defined only when a row
// printed it: a table of API keys says nothing about a reading nobody waits for.
func statusLegend(w io.Writer, notPacedRow, awaitingRow bool) {
	fmt.Fprint(w, `legend: class is free (no plan), subscription (a paid plan), budget (a
  monthly cap) or api (a key billed per call). Runway R is (1-used)/(1-elapsed)
  for the tightest active window: R >= 1 means behind pace (λ = 0, free to
  burn); R < 1 means ahead of pace (λ = clamp(1-R, 0, 1) share of list price).
  Costs within max($0.01, 5%) tie and pick the largest runway R first,
  spreading work across expiring subscriptions ahead of free gateways. Actual
  picks also depend on the task and session.
  A trailing reserved, disabled or unavailable means the router skips it:
  reserved keeps it for you alone, disabled is off, unavailable is in a
  backoff after a failure.
`)
	if notPacedRow {
		fmt.Fprintln(w, "  not quota-paced: the class has no plan to pace.")
	}
	if awaitingRow {
		fmt.Fprintln(w, "  no quota reading yet: none has been fetched since the router was turned on.")
	}
}

func task(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var r Request
	retries, asJSON, explain, dryRun, cwd := "2", false, false, false, ""
	words, rest, seen, code := parseFlags(args, stdout, stderr, flagSpec{
		vals: map[string]*string{
			"--effort": &r.Effort, "--domain": &r.Domain, "--lang": &r.Lang, "--tier": &r.Tier,
			"--profile": &r.Profile, "--model": &r.Model, "--family": &r.Family,
			"--cwd": &cwd, "--id": &r.ID, "--max-retries": &retries, "--budget": &r.BudgetUSD,
		},
		bools: map[string]*bool{
			"--resume-on-transient": &r.ResumeOnTransient, "--dry-run": &dryRun, "--json": &asJSON,
			"--explain": &explain, "--no-decider": &r.NoDecider, "--refresh": &r.Refresh,
		},
		help: TaskHelp, noDash: true, noEmpty: "--budget", pos: 2, splitDD: true,
	})
	if code != 0 {
		return max(0, code)
	}
	if r.ClaudeArgs = rest; rest != nil {
		if err := validateWorkerFlags(r.ClaudeArgs); err != nil {
			return errf(stderr, 2, "%v", err)
		}
	}
	if seen["--max-retries"] && !r.ResumeOnTransient {
		return errf(stderr, 2, "--max-retries requires --resume-on-transient")
	}
	if r.ResumeOnTransient {
		n, err := strconv.Atoi(retries)
		if err != nil || n < 0 {
			return errf(stderr, 2, "--max-retries needs a non-negative integer")
		}
		r.MaxRetries = n
	}
	// Never read a terminal stdin (would block waiting for typing, #971).
	r.Prompt = strings.Join(words, " ")
	if strings.TrimSpace(r.Prompt) == "" && !stdinIsTerminal(stdin) {
		b, _ := io.ReadAll(stdin)
		r.Prompt = string(b)
	}
	if strings.TrimSpace(r.Prompt) == "" {
		return usageErr(stderr, "dispatch needs a task: give it as words or on stdin")
	}
	if err := r.validateDomainTier(); err != nil {
		return errf(stderr, 2, "%v", err)
	}
	if !dryRun {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		// The worker's stdout is the caller's to parse, so the router's own words go to stderr.
		r.Progress = stderr
		o := Dispatch(ctx, r, cwd)
		fmt.Fprint(stdout, o.Out)
		for _, h := range o.Hints {
			errf(stderr, 0, "%s", h)
		}
		if o.Err != "" {
			errf(stderr, 0, "%s", o.Err)
		}
		if o.Aborted {
			return 130
		}
		return o.Status
	}
	c, err := LoadConfig()
	if err != nil {
		return fail(stderr, err)
	}
	d, err := Resolve(c, r)
	if err != nil {
		return fail(stderr, err)
	}
	// Previews reserve nothing and write no ledger row (--id has no effect).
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
	words, _, _, code := parseFlags(args, stdout, stderr, flagSpec{
		vals: map[string]*string{"--by": &by}, noDash: true, pos: 2,
	})
	if code != 0 {
		return max(0, code)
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
		return errf(stderr, 1, "could not record %s: %v", id, err)
	}
	if !found {
		// Locate the ledger and the command that prints its ids (GH-1032).
		errf(stderr, 1, "no route %s in the ledger (%s)", id, ledgerPath())
		return errf(stderr, 1, "route ids are printed by ccmorph router report")
	}
	fmt.Fprintf(stdout, "Route %s: accepted %s.\n", id, words[1])
	return 0
}

func firstStr(r Row, keys ...string) string {
	for _, k := range keys {
		if s, _ := r[k].(string); s != "" {
			return s
		}
	}
	return ""
}

// report checks real traffic against the router's promises; non-zero when one fails.
func report(args []string, stdout, stderr io.Writer) int {
	since, refresh := "24h", false
	if _, _, _, code := parseFlags(args, stdout, stderr, flagSpec{
		vals: map[string]*string{"--since": &since}, bools: map[string]*bool{"--refresh": &refresh}, noDash: true,
	}); code != 0 {
		return max(0, code)
	}
	m := sinceRe.FindStringSubmatch(since)
	if m == nil {
		return errf(stderr, 2, "--since is a duration such as 24h, 30m or 7d")
	}
	n, _ := strconv.ParseFloat(m[1], 64)
	_, ps, _, now, ok := loadRouterState(stderr, refresh, false)
	if !ok {
		return 1
	}
	cut := now - n*map[string]float64{"h": 3600, "m": 60, "d": 86400}[m[2]]
	reg := loadPoolRegistry()
	ledgerRows := readRows(ledgerPath())
	var rows []Row
	calls := map[string]int{}
	// Group finished attempts by logical dispatch_id (falling back to each row's
	// own id for legacy rows and hook rows) so failover retries that succeed do
	// not inflate logical failure rate, while attempt totals remain visible.
	completedByDispatch := map[string]bool{}
	causeCounts := map[string]int{}
	totalAttempts, failedAttempts := 0, 0
	for _, r := range ledgerRows {
		if ts, _ := r["ts"].(float64); ts < cut {
			continue
		}
		rows = append(rows, r)
		calls[cmp.Or(rowPoolFrom(reg, r), fmt.Sprint(r["profile"]))]++
		if r["outcome"] == nil {
			continue
		}
		totalAttempts++
		if r["outcome"] != "completed" {
			failedAttempts++
			if cause := firstStr(r, "failure_cause", "failure", "outcome"); cause != "" {
				causeCounts[cause]++
			}
		}
		key := cmp.Or(firstStr(r, "dispatch_id", "id"), fmt.Sprintf("row-%d", totalAttempts))
		completedByDispatch[key] = completedByDispatch[key] || r["outcome"] == "completed"
	}
	var failures []string
	// A missing or empty ledger has no traffic to check: a fresh router's
	// subscriptions have taken no calls because nothing ran yet, not because
	// routing starved them. Once the ledger holds any route, the no-calls
	// promise applies to enabled subscriptions that have available runway.
	haveLedgerData := len(ledgerRows) > 0
	fmt.Fprintln(stdout, "profile      calls runway")
	for _, p := range ps {
		r, _, _, known := runwayOf(p, now, "")
		fmt.Fprintf(stdout, "%-12s %5d %s\n", p.Name, calls[p.Name], paceText(p, now, false))
		switch {
		case p.Reserved && calls[p.Name] > 0:
			failures = append(failures, "reserved profile "+p.Name+" took calls")
		case !p.Reserved && p.Enabled && p.Class == "subscription" && haveLedgerData && calls[p.Name] == 0 && (!known || r >= 1.0):
			// Only flag starvation when the subscription has quota behind pace (R >= 1 or unread) and took zero calls while traffic ran.
			failures = append(failures, "subscription "+p.Name+" took no calls")
		}
	}
	finished, failed := len(completedByDispatch), 0
	for _, completed := range completedByDispatch {
		if !completed {
			failed++
		}
	}
	if failed*5 > finished {
		failures = append(failures, fmt.Sprintf("%d/%d finished routes failed (exceeds 20%%)", failed, finished))
	}
	seen, bad, preflightRejected, unroutedTotal, unroutedPinned := 0, 0, 0, 0, 0
	pinSources := map[string]int{}
	for _, r := range readRows(filepath.Join(routerDir(), "outcomes.jsonl")) {
		if ts, _ := r["ts"].(float64); ts < cut {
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
				pinSources[cmp.Or(firstStr(r, "pin_source"), "unknown")]++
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
		detail := ""
		if unroutedPinned > 0 {
			detail = " [" + formatCountMap(pinSources) + "]"
		}
		fmt.Fprintf(stdout, "unrouted: %d (pinned: %d%s; other: %d)\n",
			unroutedTotal, unroutedPinned, detail, unroutedTotal-unroutedPinned)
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
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(m[b]-m[a], strings.Compare(a, b))
	})
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(keys, ", ")
}

// reportLegend defines report's columns and both ways a profile has no runway
// reading, so the table reads without the source (GH-1032).
func reportLegend(w io.Writer) {
	fmt.Fprint(w, `legend: calls is the routes this profile took in the window; runway R is
  (1-used)/(1-elapsed) for the tightest active quota or budget window
  (R >= 1: behind pace, λ = 0; R < 1: ahead of pace, λ = clamp(1-R, 0, 1)).
  not quota-paced means the class is never paced; no quota reading yet means
  none has been fetched since the router was turned on.
`)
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
		return cmp.Compare(bt, at)
	})
	fmt.Fprintln(w, "recent routes, newest first (the ids ccmorph router report accept takes):")
	fmt.Fprintln(w, "  pass|fail records whether the run's effect held; --by SIGNAL names it.")
	if len(sorted) == 0 {
		fmt.Fprintln(w, "  none in this window")
	}
	for _, r := range sorted[:min(10, len(sorted))] {
		id := cmp.Or(firstStr(r, "caller_id"), fmt.Sprint(r["id"]))
		label := (Task{Domain: firstStr(r, "domain"), Tier: firstStr(r, "tier")}).Label()
		fmt.Fprintf(w, "  %s  %s/%s  %s  %s\n", id, r["profile"], r["model"], label, acceptedWord(r))
	}
	fmt.Fprintln(w, "ledger: "+ledgerPath())
}

// acceptedWord is what accept recorded for the route, or that none has.
func acceptedWord(r Row) string {
	word := "not accepted"
	if pass, ok := r["accepted"].(bool); ok {
		word = pickStr(pass, "accepted pass", "accepted fail")
	}
	if by := firstStr(r, "accepted_by"); by != "" {
		word += " (by " + by + ")"
	}
	return word
}
