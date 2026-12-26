package router

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

// WorkerEnv marks a delegated worker; the hooks leave its own Agent calls unrouted.
const WorkerEnv = "CCMORPH_ROUTER_WORKER"

const (
	promptCacheTTLEnv         = "CLAUDE_CODE_PROMPT_CACHE_TTL"
	subagentPromptCacheTTLEnv = "CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL"
	dispatchCacheTTL          = "5m"
	defaultDispatchSettings   = `{"env":{"` + promptCacheTTLEnv + `":"` + dispatchCacheTTL + `","` + subagentPromptCacheTTLEnv + `":"` + dispatchCacheTTL + `"}}`
)

type Request struct {
	BudgetUSD              string // optional decimal override of CCMORPH_BUDGET_USD
	ResumeOnTransient      bool
	MaxRetries             int
	Ruler, Lang            string
	Prompt                 string
	Domain, Tier           string
	Profile, Model, Effort string
	Family                 string
	ID                     string // the caller's name for this run (--id), for `router accept`
	NoDecider, Refresh     bool
	ClaudeArgs             []string          // passed to the worker's claude before -p
	Only                   []string          // profiles this route may use; nil for any
	Keep                   func(Option) bool // when set, only options it accepts may be picked
	Home                   string            // the caller session's own profile: the only warm route
	HomeModel              string            // the model that session's last turn ran, when known
	Deadline               time.Time         // the hook's budget: cached quota, no decider past it
	Progress               io.Writer         // optional stderr stream for live worker turn progress
}

func (r Request) validateDomainTier() error {
	if r.Domain != "" && !slices.Contains(Domains, r.Domain) {
		return fmt.Errorf("unknown domain %q (valid: %s)", r.Domain, strings.Join(Domains, ", "))
	}
	if r.Tier != "" && !slices.Contains(Tiers, r.Tier) {
		return fmt.Errorf("invalid tier %q (valid: %s)", r.Tier, strings.Join(Tiers, ", "))
	}
	if r.Domain != "" && !IsTiered(r.Domain) && r.Tier != "" {
		return fmt.Errorf("domain %q is not tiered; omit --tier", r.Domain)
	}
	return nil
}

type Decision struct {
	BenchmarksAt string   `json:"benchmarks_at,omitempty"`
	Pick         *Option  `json:"pick"`
	Task         Task     `json:"task"`
	Shortlist    []Option `json:"shortlist"`
	Dropped      []string `json:"dropped"`
	Notes        []string `json:"notes"`
	ranked       []Option
}

// Decide picks where one task runs.
func Decide(c Config, r Request) (Decision, error) {
	// The ledger writes that follow share the route's budget: a hook's own
	// deadline, else the bounded default.
	armLock(r.Deadline)
	var d Decision
	if err := r.validateDomainTier(); err != nil {
		return d, err
	}
	decider := c.Decider
	classifier := c.Classifier
	if r.NoDecider {
		decider = nil
		classifier = nil
	}
	if r.Domain != "" && (r.Tier != "" || !IsTiered(r.Domain)) {
		d.Task = Task{Domain: r.Domain, Tier: r.Tier, Source: "given"}
	} else {
		timeout := 10 * time.Second
		if !r.Deadline.IsZero() {
			timeout = min(timeout, time.Until(r.Deadline)/2)
		}
		var note string
		d.Task, note = classifyTask(r.Prompt, decider, classifier, timeout)
		if note != "" {
			d.Notes = append(d.Notes, note)
		}
		if r.Domain != "" {
			d.Task.Domain = r.Domain
		}
		if r.Tier != "" {
			d.Task.Tier, d.Task.Source = r.Tier, "given"
		}
	}
	d.Task.Lang = r.Lang
	if d.Task.Lang == "" && d.Task.Domain == "writing" && hasHan(r.Prompt) {
		d.Task.Lang = "zh"
	}
	if !IsTiered(d.Task.Domain) {
		d.Task.Tier = ""
	}
	if r.Tier == "" {
		d.Task = Capped(d.Task, c.TierCap)
	}
	if r.Profile != "" && r.Model != "" {
		// A named profile and model is the caller's choice: run it as named, past
		// every routing filter (disabled, reserved, advisor-only), or fail loudly.
		if r.Family != "" { // a family cannot narrow a pair already named; never drop it silently
			return d, fmt.Errorf("family %q cannot narrow a named profile and model; name the family or the model, not both", r.Family)
		}
		if r.Refresh && knownRouterProfile(r.Profile) { // the pair runs as named; the caller still asked for a live reading now
			readQuota(profileNames(), true, false)
		}
		conf, pool, err := checkExplicitPin(c, r.Profile, r.Model)
		if err != nil {
			return d, err
		}
		effort := r.Effort
		if effort == "" {
			effort = defaultEffort(d.Task)
		}
		d.Pick = &Option{Profile: conf, Pool: pool, Model: r.Model, Effort: effort}
		d.Shortlist = []Option{*d.Pick}
		return d, nil
	}
	profiles, notes := Profiles(c, r.Refresh, !r.Deadline.IsZero(), r.Only)
	if len(profiles) == 0 {
		return d, errors.New("no ccmorph profiles")
	}
	d.Notes = append(d.Notes, notes...)
	stats := banditStatsFor(ledgerPath())
	pin := taskPin(c, d.Task, r)
	if pin.floor != nil {
		d.BenchmarksAt = pin.floor.at
		d.Notes = append(d.Notes, pin.floor.description())
	}
	labels := labelerWith(c, profiles, decider, classifier, r.Deadline, false)
	opts, dropped, err := Options(d.Task, profiles, labels, c.Domains, nowSec(), pin)
	if err != nil {
		return d, err
	}
	opts = slices.DeleteFunc(opts, r.drops)
	markCold(r.Home, r.HomeModel, opts)
	pin.score(c, opts, d.Task, stats)
	d.Dropped = dropped
	d.ranked = Choose(opts, c.Order)
	if len(d.ranked) == 0 {
		return d, nil
	}
	d.Pick = &d.ranked[0]
	d.Shortlist = d.ranked[:min(8, len(d.ranked))]
	return d, nil
}

func hasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// drops is an option the request's family or keep filter rules out.
func (r Request) drops(o Option) bool {
	return r.Family != "" && o.Family != r.Family || r.Keep != nil && !r.Keep(o)
}

// taskPin is what the caller or config fixed for this task: the named
// profile, model and effort, the tier's only-list, and the configured order.
// An explicit empty only-list is kept ([] allows no model, nil allows any), and
// a named model ignores the tier's list. Decide and status's preview both take
// their pin here, so the screen cannot describe a filter the router does not use.
func taskPin(c Config, t Task, r Request) Pin {
	var index *benchmarkIndex
	if r.Model == "" && benchmarkMetric(t) != "" {
		index = loadBenchmarksForDeadline(c, r.Refresh, r.Deadline)
	}
	return index.taskPin(c, t, r)
}

func (index *benchmarkIndex) taskPin(c Config, t Task, r Request) Pin {
	pin := Pin{Profile: r.Profile, Model: r.Model, Effort: r.Effort, Order: c.Order}
	if only, ok := c.Only[t.Tier]; ok && r.Model == "" {
		pin.Only = append([]string{}, only...)
	}
	if pin.Model == "" && pin.Only == nil {
		pin.floor = index.floor(c, t, r)
	}
	return pin
}

// accountRefusal is a hard failure the account caused (quota, auth), not the model.
func accountRefusal(hard string) bool { return hard == "quota" || hard == "auth" }

func newID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

// maxStoredBrief bounds the brief kept on an open ledger row until it settles.
const maxStoredBrief = 2048

func capBrief(s string) string {
	if len(s) <= maxStoredBrief {
		return s
	}
	// Back up to a valid UTF-8 rune boundary so multibyte text is never split.
	n := maxStoredBrief
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n]
}

func reserve(id string, d Decision, brief string, extra Row) {
	row := Row{"id": id, "ts": nowSec(), "domain": d.Task.Domain, "tier": d.Task.Tier, "tier_source": d.Task.Source,
		"profile": d.Pick.Profile, "model": d.Pick.Model, "family": d.Pick.Family, "effort": d.Pick.Effort,
		"brief": capBrief(brief), "outcome": nil}
	if d.Pick.Pool != "" {
		row["pool"] = d.Pick.Pool
	}
	for k, v := range extra {
		row[k] = v
	}
	if err := ledgerAppend(row); err != nil {
		reportLedgerError(id, err)
	}
}

// Outcome is one dispatch as its caller sees it: the worker's stdout unchanged,
// the router's own account of a failure, complete()'s notes, and the exit
// status (the worker's unless dispatch reports a typed failure or deadline).
type Outcome struct {
	Out     string
	Err     string // "" on success
	Hints   []string
	Status  int
	Aborted bool // the caller cancelled
}

// Dispatch runs delegated work through `ccmorph run`. The request carries the
// caller's whole say — domain, tier, pins, family, decider and refresh included —
// and every one of them routes this dispatch as surely as it routes
// `dispatch --dry-run`. One deadline bounds routing and every attempt. An
// account refusal (quota, auth) is retried once: first at the same tier on an
// eligible profile, and when that tier has none, at another tier for the same
// domain; only when the worker ran no tool, so a retry never repeats a side
// effect. A pinned profile or model is retried as named, never swapped. Opt-in
// transient retries stay on the selected route. Cancelling ctx kills the worker.
func Dispatch(ctx context.Context, r Request, cwd string) Outcome {
	fail := func(msg string) Outcome { return Outcome{Err: msg, Status: 1} }
	if strings.TrimSpace(r.Prompt) == "" {
		return fail("the router needs a non-empty prompt")
	}
	if err := r.validateDomainTier(); err != nil {
		return fail(err.Error())
	}
	policy, err := dispatchPolicy(r)
	if err != nil {
		return Outcome{Status: 2, Err: err.Error()}
	}
	prompt := r.Prompt
	c, err := LoadConfig()
	if err != nil {
		return fail(ConfigPath() + ": " + err.Error())
	}
	if r.NoDecider {
		c.Decider = nil
		c.Classifier = nil
	}
	if raw := strings.TrimSpace(os.Getenv("CCMORPH_DEADLINE")); raw != "" {
		ts, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ts <= 0 {
			return fail(fmt.Sprintf("CCMORPH_DEADLINE has invalid value %q; it takes unix epoch seconds", raw))
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(ts, 0))
		defer cancel()
	}
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(c.Timeout*float64(time.Second)))
		defer cancel()
	}
	deadline, _ := ctx.Deadline()
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if !paths.IsDir(cwd) {
		return fail("cwd is not a directory: " + cwd)
	}
	var o Outcome
	var attempts []string
	source := ""
	explicitTier := r.Tier != ""
	pinnedPair := r.Profile != "" && r.Model != ""
	dispatchID := newID("dispatch")
	maxAttempts := 3
	if pinnedPair {
		// Decide always returns the exact pinned (profile, model), so retrying
		// after an auth/quota refusal can only relaunch the same failing pair.
		maxAttempts = 1
	}
	var firstTask Task
	for attempt := range maxAttempts {
		if ctx.Err() == context.DeadlineExceeded { // checked again before a retry's worker starts
			o.Status = 124
			attempts = append(attempts, "the deadline passed before a worker could start")
			break
		}
		if stop := policy.check(); stop != nil {
			return *stop
		}
		var d Decision
		var err error
		if attempt == 0 {
			d, err = decideBy(deadline, c, r)
		} else {
			d, err = decideRetry(deadline, c, r, firstTask, explicitTier)
		}
		if err == errStopped {
			o.Status = 124
			attempts = append(attempts, "routing ran past the deadline")
			break
		}
		if err != nil {
			if attempt == 0 {
				if err := outcomeAppend(Row{
					"ts":          nowSec(),
					"event":       "preflight_rejected",
					"dispatch_id": dispatchID,
					"profile":     r.Profile,
					"model":       r.Model,
					"reason":      err.Error(),
				}); err != nil {
					reportLedgerError("outcome for "+dispatchID, err)
				}
			}
			attempts = append(attempts, err.Error())
			o.Status = 1
			break
		}
		r.Domain, r.Tier = d.Task.Domain, d.Task.Tier
		if source == "" {
			source = d.Task.Source
			firstTask = d.Task
		}
		d.Task.Source = source // a retry keeps who chose the tier
		if d.Pick == nil {
			miss := "no next available profile at the same or another tier"
			if r.Family != "" {
				miss = "no next available profile serves family " + r.Family + " at the same or another tier"
			}
			if attempt == 0 {
				if err := outcomeAppend(Row{
					"ts":          nowSec(),
					"event":       "preflight_rejected",
					"dispatch_id": dispatchID,
					"profile":     r.Profile,
					"model":       r.Model,
					"reason":      miss,
				}); err != nil {
					reportLedgerError("outcome for "+dispatchID, err)
				}
			}
			attempts = append(attempts, miss)
			if o.Status == 0 {
				o.Status = 1
			}
			break
		}
		job := newID("delegate")
		startedAt := nowSec()
		if !claimProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt) && !pinnedPair {
			if attempt+1 < maxAttempts {
				continue
			}
			attempts = append(attempts, fmt.Sprintf("%s/%s: probe already in flight", d.Pick.Profile, d.Pick.Model))
			if o.Status == 0 {
				o.Status = 1
			}
			break
		}
		extra := Row{"ts": startedAt, "dispatch_id": dispatchID, "attempt": attempt + 1}
		if r.ID != "" {
			extra["caller_id"] = r.ID // the caller's name for the run, so `router accept` can settle it later
		}
		reserve(job, d, prompt, extra)
		w, cf := policy.run(ctx, c, r, d.Pick, cwd, job, deadline)

		if ctx.Err() == context.DeadlineExceeded {
			w.status = 124
			cf = ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: cf.Phase, LegacyKind: "timeout"}
		} else if ctx.Err() != nil {
			releaseProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt)
			if _, err := ledgerUpdate(job, Row{"outcome": "error", "failure": "aborted", "finished": nowSec()}); err != nil {
				reportLedgerError(job, err)
			}
			return Outcome{Aborted: true, Out: w.out, Status: 130}
		}
		o.Out, o.Status = w.out, w.status
		if cf.Cause != CauseNone {
			failText := w.answer + "\n" + w.errText + "\n" + w.apiError
			upd := Row{"outcome": "error", "failure": cf.LegacyKind, "failure_cause": string(cf.Cause), "exit_code": w.status}
			if cf.Scope != ScopeNone {
				upd["failure_scope"] = string(cf.Scope)
			}
			if cf.Phase != "" {
				upd["exec_phase"] = string(cf.Phase)
			}
			if hint := completeClassifiedWith(c, job, failText, cf, turnUsage{}, startedAt, upd); hint != "" {
				o.Hints = append(o.Hints, hint)
			}
			attempts = append(attempts, fmt.Sprintf("%s/%s: %s (exit %d)", d.Pick.Profile, d.Pick.Model, cf.LegacyKind, w.status))
			if last := strings.TrimSpace(w.answer + "\n" + w.errText); last != "" {
				attempts = append(attempts, "worker said:\n"+last)
			}
			if o.Status == 0 {
				o.Status = 1
			}
			canFailover := !pinnedPair && cf.Failover && cf.Phase != PhaseStarted && !w.toolRan
			if !canFailover {
				break // the model answered, ran out of time, acted, was pinned, or the request itself was invalid
			}
			continue
		}
		completeClassifiedWith(c, job, w.answer, ClassifiedFailure{}, w.usage, startedAt, Row{"exit_code": w.status})
		return o
	}
	if !o.Aborted {
		o.Err = strings.Join(attempts, "; ")
	}
	return o
}

// decideRetry routes an account-refusal retry. It first keeps the failed
// task's tier and filters, so a sibling profile can take the brief; only when
// that tier has no eligible pick does it try the other tiers for the same
// domain. Every candidate still goes through Decide, so a caller's profile,
// model, family or only filters are never bypassed.
func decideRetry(deadline time.Time, c Config, r Request, task Task, explicitTier bool) (Decision, error) {
	d, err := decideBy(deadline, c, r)
	if err != nil || d.Pick != nil {
		return d, err
	}
	var altErr error
	for _, tier := range retryTiers(task, explicitTier, c.TierCap) {
		alt := r
		alt.Tier = tier
		ad, aerr := decideBy(deadline, c, alt)
		if aerr == errStopped {
			return Decision{}, aerr
		}
		if aerr != nil {
			if altErr == nil {
				altErr = aerr
			}
			continue
		}
		if ad.Pick != nil {
			return ad, nil
		}
	}
	if altErr != nil {
		return Decision{}, altErr
	}
	return d, nil
}

// retryTiers returns the other tiers a failover retry may try after task.Tier
// has no eligible pick, nearest capability first and the lower tier on a tie.
// A configured tier cap still applies unless the caller named the tier; a
// candidate that caps back to a tier already tried is dropped.
func retryTiers(task Task, explicitTier bool, caps map[string]string) []string {
	start := slices.Index(Tiers, task.Tier)
	if !IsTiered(task.Domain) || start < 0 {
		return nil
	}
	seen := map[string]bool{task.Tier: true}
	var out []string
	for dist := 1; len(out) < len(Tiers)-1 && dist < len(Tiers); dist++ {
		for _, i := range []int{start - dist, start + dist} {
			if i < 0 || i >= len(Tiers) {
				continue
			}
			tier := Tiers[i]
			if !explicitTier {
				tier = Capped(Task{Domain: task.Domain, Tier: tier}, caps).Tier
			}
			if seen[tier] {
				continue
			}
			seen[tier] = true
			out = append(out, tier)
		}
	}
	return out
}

var errStopped = errors.New("stopped")

// decideBy is Decide bounded by the dispatch deadline: a slow quota refresh or
// decider call never holds a dispatch past it. A caller's cancel lets routing
// finish, so the ledger records the pick the aborted worker would have run.
// Decide itself runs on past the deadline; its result is dropped.
func decideBy(deadline time.Time, c Config, r Request) (Decision, error) {
	if deadline.IsZero() {
		return Decide(c, r)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	type result struct {
		d   Decision
		err error
	}
	ch := make(chan result, 1)
	go func() { d, err := Decide(c, r); ch <- result{d, err} }()
	select {
	case x := <-ch:
		return x.d, x.err
	case <-ctx.Done():
		return Decision{}, errStopped
	}
}

// withDefaultCacheTTL ensures a headless dispatch worker defaults both prompt
// cache TTLs to 5m via --settings (which wins over ~/.claude/settings.json's
// env block, where interactive sessions may keep 1h). A caller-supplied
// --settings (last flag wins, matching Claude CLI) is merged in place without
// overwriting explicit TTL keys, resolving relative file paths against cwd.
func withDefaultCacheTTL(claudeArgs []string, cwd string) []string {
	idx, val, eq := -1, "", false
	for i := 0; i < len(claudeArgs); i++ {
		a := claudeArgs[i]
		if a == "--settings" && i+1 < len(claudeArgs) {
			idx, val, eq = i+1, claudeArgs[i+1], false
			i++
		} else if after, ok := strings.CutPrefix(a, "--settings="); ok {
			idx, val, eq = i, after, true
		}
	}
	if idx < 0 {
		out := make([]string, 0, len(claudeArgs)+2)
		return append(append(out, "--settings", defaultDispatchSettings), claudeArgs...)
	}
	raw := []byte(strings.TrimSpace(val))
	if len(raw) == 0 || raw[0] != '{' {
		path := val
		if !filepath.IsAbs(path) && cwd != "" {
			path = filepath.Join(cwd, path)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return claudeArgs
		}
		raw = b
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return claudeArgs
	}
	env, ok := obj["env"].(map[string]any)
	if !ok {
		if obj["env"] != nil {
			return claudeArgs
		}
		env = map[string]any{}
	}
	changed := false
	for _, k := range []string{promptCacheTTLEnv, subagentPromptCacheTTLEnv} {
		if _, set := env[k]; !set {
			env[k] = dispatchCacheTTL
			changed = true
		}
	}
	if !changed {
		return claudeArgs
	}
	obj["env"] = env
	merged, err := json.Marshal(obj)
	if err != nil {
		return claudeArgs
	}
	out := slices.Clone(claudeArgs)
	if eq {
		out[idx] = "--settings=" + string(merged)
	} else {
		out[idx] = string(merged)
	}
	return out
}

// workerRun is one attempt: its stdout as the caller asked for it, the final
// answer within it, its stderr, its exit status, and whether it ran a tool.
type workerRun struct {
	usage                         turnUsage
	out, answer, errText          string
	status                        int
	toolRan                       bool
	streamParsed                  bool
	realTurns                     int
	session, stopReason, apiError string
	isError                       bool
}

// runWorker runs one attempt in its own process group, killed whole on timeout,
// cancel or exit: ccmorph can leave children behind. A caller's CCMORPH_TASK
// stays the worker's, so its spend lands on the caller's tag; CCMORPH_DEADLINE
// tells the worker when it is killed, in epoch seconds. Default output and transient retries use
// stream-json to observe tool calls. JSON callers get only the final result line.
func (p *launchPolicy) runWorker(ctx context.Context, pick *Option, prompt, cwd, job string, deadline time.Time, claudeArgs []string, progress io.Writer) workerRun {
	argv := []string{"run", pick.Profile, "--model", pick.Model, "--", "--effort", pick.Effort}
	if !slices.Contains(claudeArgs, "--strict-mcp-config") {
		argv = append(argv, "--strict-mcp-config")
	}
	workerArgs := withDefaultCacheTTL(claudeArgs, cwd)
	stream := !slices.ContainsFunc(workerArgs, func(a string) bool { return a == "--output-format" || strings.HasPrefix(a, "--output-format=") })
	if stream {
		argv = append(argv, "--output-format", "stream-json", "--verbose")
	}
	argv = append(append(argv, workerArgs...), "-p", prompt)
	cmd := exec.Command("ccmorph", argv...)
	cmd.Dir = cwd
	task := p.task
	if task == "" {
		task = job
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "CCMORPH_DEADLINE=") ||
			strings.HasPrefix(kv, "CCMORPH_TASK=") ||
			strings.HasPrefix(kv, "CCMORPH_BUDGET_REMAINING_USD=") ||
			((p.budget > 0 || p.explicit) && strings.HasPrefix(kv, "CCMORPH_BUDGET_USD="))
	})
	env = append(env, "CCMORPH_TASK="+task, WorkerEnv+"=1")
	if p.budget > 0 || p.explicit {
		env = append(env, "CCMORPH_BUDGET_USD="+strconv.FormatFloat(p.budget, 'f', -1, 64))
	}
	if p.budget > 0 {
		env = append(env, "CCMORPH_BUDGET_REMAINING_USD="+strconv.FormatFloat(p.remaining, 'f', -1, 64))
	}
	if !deadline.IsZero() {
		env = append(env, fmt.Sprintf("CCMORPH_DEADLINE=%d", deadline.Unix()))
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out, errb strings.Builder
	cmd.Stderr = &errb
	var stdoutPipe io.ReadCloser
	if stream && (progress != nil || p.jsonResult) {
		var err error
		stdoutPipe, err = cmd.StdoutPipe()
		if err != nil {
			return workerRun{errText: err.Error(), status: 1}
		}
	} else {
		cmd.Stdout = &out
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return workerRun{errText: err.Error(), status: 1}
	}
	// Write the start line before spawning the stdout reader so progress stays single-writer.
	if progress != nil {
		fmt.Fprintf(progress, "ccmorph: router: started %s/%s (effort %s, job %s, pid %d)\n",
			pick.Profile, pick.Model, pick.Effort, job, cmd.Process.Pid)
	}
	var sr streamReader
	done := make(chan error, 1)
	if stdoutPipe != nil {
		go func() {
			rd := bufio.NewReader(stdoutPipe)
			for {
				line, err := rd.ReadString('\n')
				if line != "" {
					out.WriteString(line)
					sr.feed(line, progress, start)
				}
				if err != nil {
					break
				}
			}
			done <- cmd.Wait()
		}()
	} else {
		go func() { done <- cmd.Wait() }()
	}
	w := workerRun{}
	select {
	case err := <-done:
		if ee, ok := err.(*exec.ExitError); ok {
			w.status = ee.ExitCode()
			if w.status < 0 {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					w.status = 128 + int(ws.Signal())
				} else {
					w.status = 1
				}
			}
		} else if err != nil {
			w.status = 1
		}
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		w.status = 124
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	w.out, w.answer, w.errText = out.String(), out.String(), errb.String()
	if !stream {
		w.toolRan = true // a format the caller chose hides the tool calls: never assume none ran
		return w
	}
	if stdoutPipe == nil {
		for line := range strings.SplitSeq(w.out, "\n") {
			sr.feed(line, nil, time.Time{})
		}
	}
	if sr.ok {
		w.out, w.answer, w.toolRan, w.usage = sr.answer, sr.answer, sr.toolRan, sr.usage
		w.streamParsed, w.realTurns = true, sr.realTurns
		w.session, w.stopReason, w.isError, w.apiError = sr.session, sr.stopReason, sr.isError, sr.apiError
	}
	if p.jsonResult {
		w.out = sr.resultLine
	}
	return w
}

type streamEvent struct {
	Session    string          `json:"session_id"`
	IsError    bool            `json:"is_error"`
	StopReason string          `json:"stop_reason"`
	Error      json.RawMessage `json:"error"`
	Usage      turnUsage       `json:"usage"`
	Type       string          `json:"type"`
	Result     string          `json:"result"`
	Message    struct {
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Name string `json:"name"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

// An error may be a worker code or a provider error object. An unfamiliar
// shape must not discard the event's session, tool calls or final answer.
func (ev streamEvent) errorCode() string {
	if len(ev.Error) == 0 {
		return ""
	}
	var code string
	if json.Unmarshal(ev.Error, &code) == nil {
		return code
	}
	var provider struct {
		Type string `json:"type"`
		Code string `json:"code"`
	}
	if json.Unmarshal(ev.Error, &provider) == nil {
		return strings.TrimSpace(provider.Type + " " + provider.Code)
	}
	return ""
}

func formatElapsed(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	if s < 3600 {
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh%02dm%02ds", s/3600, (s%3600)/60, s%60)
}

// streamReader parses Claude Code's stream-json lines in a single pass, tracking
// the final result and tool activity while optionally printing concise progress
// lines to stderr.
type streamReader struct {
	session, stopReason, apiError string
	isError                       bool
	usage                         turnUsage
	answer, resultLine            string
	toolRan                       bool
	ok                            bool
	turns                         int
	realTurns                     int
}

func (sr *streamReader) feed(line string, progress io.Writer, start time.Time) {
	var ev streamEvent
	if json.Unmarshal([]byte(line), &ev) != nil || ev.Type == "" {
		return
	}
	sr.ok = true
	if ev.Session != "" {
		sr.session = ev.Session
	}
	switch ev.Type {
	case "assistant":
		sr.turns++
		sr.stopReason, sr.apiError = ev.Message.StopReason, ev.errorCode()
		var tools []string
		textChars := 0
		thinking := false
		for _, b := range ev.Message.Content {
			switch b.Type {
			case "tool_use":
				sr.toolRan = true
				if b.Name != "" && !slices.Contains(tools, b.Name) {
					tools = append(tools, b.Name)
				}
			case "text":
				textChars += utf8.RuneCountInString(b.Text)
			case "thinking":
				thinking = true
			}
		}
		// Synthetic turns emitted by Claude Code on pre-inference API errors
		// carry util.SyntheticModel and must not count as real model inference.
		if ev.Message.Model != util.SyntheticModel && (sr.apiError == "" || len(tools) > 0) {
			sr.realTurns++
		}
		if progress == nil {
			return
		}
		elapsed := formatElapsed(time.Since(start))
		switch {
		case len(tools) > 0:
			fmt.Fprintf(progress, "ccmorph: router: [%s] turn %d: %s\n", elapsed, sr.turns, strings.Join(tools, ", "))
		case textChars > 0:
			fmt.Fprintf(progress, "ccmorph: router: [%s] turn %d: text (%d chars)\n", elapsed, sr.turns, textChars)
		case thinking:
			fmt.Fprintf(progress, "ccmorph: router: [%s] turn %d: thinking\n", elapsed, sr.turns)
		}
	case "result":
		sr.usage = ev.Usage
		sr.isError = ev.IsError
		if ev.StopReason != "" {
			sr.stopReason = ev.StopReason
		}
		if code := ev.errorCode(); code != "" {
			sr.apiError = code
		}
		sr.answer, sr.resultLine = ev.Result, line
		if progress != nil {
			unit := "turns"
			if sr.turns == 1 {
				unit = "turn"
			}
			fmt.Fprintf(progress, "ccmorph: router: [%s] done (%d %s)\n", formatElapsed(time.Since(start)), sr.turns, unit)
		}
	}
}

var (
	protocolFailures = []struct {
		kind string
		re   *regexp.Regexp
	}{
		{"quota", regexp.MustCompile(`(?i)\b429\b|monthly budget cap`)},
		{"auth", regexp.MustCompile(`\b(?:401|403)\b`)},
		{"timeout", regexp.MustCompile(`(?i)\b(?:timed?\s*out|timeout|deadline exceeded)\b`)},
	}
	cliErrorPrefix = regexp.MustCompile(`(?i)^\s*(?:(?:api )?(?:error|failed)\s*:|monthly budget cap\b)`)
)

// hardFailure detects structured protocol/transport failures (HTTP 429/401/403,
// ccmorph's own monthly budget cap notice, Go transport timeouts, empty output)
// without English keyword heuristics.
func hardFailure(text string, isError bool, status string) string {
	isError = isError || cliErrorPrefix.MatchString(text)
	for _, p := range protocolFailures {
		if p.re.MatchString(status) || isError && p.re.MatchString(text) {
			return p.kind
		}
	}
	if strings.TrimSpace(text) == "" {
		return "empty"
	}
	return ""
}

// classifyFailure identifies a failed run using protocol codes first, then
// model judgment via the configured decider/classifier for unstructured errors.
func classifyFailure(c Config, text string, isError bool, status string) string {
	if kind := hardFailure(text, isError, status); kind != "" {
		return kind
	}
	if !isError {
		return ""
	}
	if kind := judgeFailure(c.Decider, c.Classifier, text, judgeTimeout); kind != "" {
		return kind
	}
	return "error"
}

// turnUsage holds summed token counts captured from a completed subagent run.
type turnUsage struct {
	In         int64 `json:"input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	Out        int64 `json:"output_tokens"`
}

func (u turnUsage) total() int64 { return u.In + u.CacheRead + u.CacheWrite + u.Out }

func (u *turnUsage) add(v turnUsage) {
	u.In += v.In
	u.CacheRead += v.CacheRead
	u.CacheWrite += v.CacheWrite
	u.Out += v.Out
}

func (u turnUsage) fields(model string) Row {
	if u.total() <= 0 {
		return nil
	}
	r := Row{
		"in_tok":      u.In,
		"cache_read":  u.CacheRead,
		"cache_write": u.CacheWrite,
		"out_tok":     u.Out,
	}
	if model != "" {
		if cost, ok := shim.CachedOwnedPriceBook("").EstimateTokens(model, u.In, u.CacheRead, u.CacheWrite, u.Out); ok {
			r["cost"] = math.Round(cost*1e6) / 1e6
		}
	}
	return r
}

// complete settles a route's outcome and returns a hint for the caller, if any.
func complete(c Config, id, text, hard string) string {
	return completeWithUsage(c, id, text, hard, turnUsage{})
}

func completeWithUsage(c Config, id, text, hard string, usage turnUsage) string {
	return completeClassified(c, id, text, classifyOutcome(text, hard, PhaseUnknown), usage, 0)
}

func completeClassified(c Config, id, text string, cf ClassifiedFailure, usage turnUsage, startedAt float64) string {
	return completeClassifiedWith(c, id, text, cf, usage, startedAt, nil)
}

func completeClassifiedWith(c Config, id, text string, cf ClassifiedFailure, usage turnUsage, startedAt float64, extra Row) string {
	row := findLedgerRow(id)
	if row == nil {
		return ""
	}
	profile, model := fmt.Sprint(row["profile"]), fmt.Sprint(row["model"])
	effort, _ := row["effort"].(string)
	if startedAt == 0 {
		startedAt, _ = row["ts"].(float64)
	}
	if row["outcome"] != nil {
		// Sync calls settle in PostToolUse before SubagentStop reports the
		// subagent's transcript: still attach measured token usage once.
		if row["in_tok"] == nil {
			if uf := usage.fields(model); len(uf) > 0 {
				if _, err := ledgerUpdate(id, uf); err != nil {
					reportLedgerError(id, err)
				}
			}
		}
		return ""
	}
	pool := rowPoolFrom(loadPoolRegistry(), row)
	routerProf := profile
	if pool != "" {
		routerProf = pool
	}
	settleWith := func(dst Row, rearmNow float64) {
		// Always settle any leftover single-probe lease in one lock: branches that
		// already wrote a new backoff or cleared the file are fast no-ops, non-
		// availability outcomes release without stranding the route for 120s, and
		// availability failures re-arm expired parent half-open leases.
		settleProbeLeases(profile, routerProf, model, startedAt, rearmNow)
		for k, v := range usage.fields(model) {
			dst[k] = v
		}
		maps.Copy(dst, extra)
		if _, err := ledgerUpdate(id, dst); err != nil {
			reportLedgerError(id, err)
		}
	}
	settle := func(dst Row) { settleWith(dst, 0) }
	now := nowSec()
	hard := cf.LegacyKind
	if cf.Cause == CauseNone || hard == "" {
		for _, p := range []string{profile, pool} {
			if p == "" {
				continue
			}
			clearUnavailableAfter(p, startedAt)
			clearUnavailableAfter(p+"/"+model, startedAt)
			clearCapabilityAfter(p, model, effort, startedAt)
		}
		settle(Row{"outcome": "completed", "quality": nil, "finished": now})
		return ""
	}
	switch hard {
	case "error", "empty", "timeout", "quota", "auth":
		// Handled below by typed Cause and Scope.
	default:
		settle(Row{"outcome": hard, "finished": now})
		return ""
	}
	// Caller/request-level 400s (e.g. context length exceeded) are not a fault
	// of the selected model: settle without poisoning capability or availability.
	if cf.Cause == CauseRequestInvalid {
		settle(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s rejected the request (not a model outage).", routerProf, model)
	}
	// Effort incompatibility is stored in the capability store scoped strictly
	// to (profile, model, effort), leaving other efforts on the same model usable.
	if cf.Cause == CauseEffortUnsupported {
		markCapabilityUnsupported(routerProf, model, effort, "effort "+effort+" unsupported", now)
		settle(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s does not support effort %s; trying another route.", routerProf, model, effort)
	}
	// Unserved / missing-provider model mismatch is stored in the capability
	// store scoped to (profile, model) until config changes or retention expires.
	if cf.Cause == CauseModelUnsupported {
		markCapabilityUnsupported(routerProf, model, "", "model unsupported", now)
		settle(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s is not served by upstream; trying another route.", routerProf, model)
	}

	var matched *Profile
	if accountRefusal(hard) {
		ps, _ := Profiles(c, false, true, []string{profile})
		for i := range ps {
			if pool != "" && ps[i].Name == pool {
				matched = &ps[i]
				break
			}
			if pool == "" && len(ps) > 1 && slices.Contains(ps[i].Models, model) {
				matched = &ps[i]
				break
			}
		}
		// Never fall back to pausing the base conf when split pools exist and
		// this model did not match any known pool.
		if matched == nil && len(ps) == 1 && (ps[0].Conf == "" || ps[0].Conf == ps[0].Name) {
			matched = &ps[0]
		}
	}
	// A row sent through the edge or the agent proxy records the pick before anything
	// served it: a quota or auth refusal may be the session's own account's, so no
	// pause lands on the picked profile. A timeout or empty answer is still the
	// picked model's and backs it off below.
	if accountRefusal(hard) && (row["edge"] != nil || row["proxy"] != nil) {
		settle(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s failed after %s; retry the same brief at the same tier, or another tier if none can serve it.", profile, model, hard)
	}
	settleFailure := func(dst Row) { settleWith(dst, now) }
	if matched == nil || matched.Class != "subscription" {
		if cf.Cause == CauseBalance {
			// Balance is account-wide (shared across any split pools on profile)
			// and intentionally not a quota-lockout reason: gateway balance
			// headroom is never proven by a subscription quota sweep.
			markBackoffWithMin(profile, now, balanceBackoffReason, cf.RetryAfter)
			settleFailure(Row{"outcome": hard, "finished": now})
			return fmt.Sprintf("router: %s backed off after %s; retry the same brief on the next profile or another tier.", profile, hard)
		}
		if (cf.Cause == CauseAuth || cf.Cause == CauseError || cf.Cause == CauseTimeout) && cf.Scope == ScopeProvider {
			// Provider-wide auth or pre-launch outages belong to the base account
			// conf so sibling split pools on the same account are paused together.
			markBackoffWithMin(profile, now, hard, cf.RetryAfter)
			settleFailure(Row{"outcome": hard, "finished": now})
			return fmt.Sprintf("router: %s backed off after %s; retry the same brief on the next profile or another tier.", profile, hard)
		}
		if cf.Cause == CauseQuota && hasActiveSiblingQuotaBackoff(routerProf, model, now) {
			markBackoffWithMin(profile, now, balanceBackoffReason, cf.RetryAfter)
			settleFailure(Row{"outcome": hard, "finished": now})
			return fmt.Sprintf("router: %s backed off after %s; retry the same brief on the next profile or another tier.", profile, hard)
		}
		markBackoffWithMin(routerProf+"/"+model, now, hard, cf.RetryAfter)
		settleFailure(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s backed off after %s; retry the same brief at the same tier, or another tier if none can serve it.", routerProf, model, hard)
	}
	if cf.Cause == CauseAuth {
		// Auth is shared across all split pools of a subscription account (e.g.
		// agy:claude and agy:gemini share one login), so pause the base profile.
		markBackoffWithMin(profile, now, "auth", cf.RetryAfter)
		settleFailure(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s backed off after %s; retry the same brief at the same tier on the next profile, or another tier if none can serve it.", profile, hard)
	}
	// Pause only the pool that refused (e.g. "agy:claude"), leaving any
	// sibling pool on the same provider ("agy:gemini") available. A spent
	// covering window pins the pause to its reset; with no spent window the
	// live 429 may have been a transient burst, so it backs off instead of
	// locking the account until a multi-day weekly reset (#1786).
	if until, spent := spentQuotaReset(*matched, model, now); spent {
		if cf.RetryAfter > 0 {
			until = max(until, now+cf.RetryAfter)
		}
		markUnavailableReason(matched.Name, until, quotaLockoutReason)
		settleFailure(Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s unavailable until reset after %s; retry the same brief at the same tier on the next profile, or another tier if none can serve it.", matched.Name, hard)
	}
	markBackoffWithMin(matched.Name, now, quotaBackoffReason, cf.RetryAfter)
	settleFailure(Row{"outcome": hard, "finished": now})
	return fmt.Sprintf("router: %s backed off after %s; retry the same brief at the same tier on the next profile, or another tier if none can serve it.", matched.Name, hard)
}
