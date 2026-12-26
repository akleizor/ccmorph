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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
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

// Resolve picks where one task runs.
func Resolve(c Config, r Request) (Decision, error) {
	// The ledger writes that follow share the route's budget: a hook's own
	// deadline, else the bounded default.
	armLock(r.Deadline)
	var d Decision
	if err := r.validateDomainTier(); err != nil {
		return d, err
	}
	decider := c.Decider
	classifier := c.Classifier
	if r.NoDecider || r.Profile != "" && r.Model != "" {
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
			return d, errors.New(note)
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
	d.Dropped = dropped
	d.ranked = rankCandidates(d.Task, opts, c, pin, stats)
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
	maps.Copy(row, extra)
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
// eligible profile, and when that tier has none, at a lower tier for the same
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
	policy.args, err = workerSettings(policy.args, cwd)
	if err != nil {
		return Outcome{Status: 2, Err: err.Error()}
	}
	var o Outcome
	var attempts []string
	source := ""

	pinnedPair := r.Profile != "" && r.Model != ""
	dispatchID := newID("dispatch")
	maxAttempts := 3
	if pinnedPair {
		// Resolve always returns the exact pinned (profile, model), so retrying
		// after an auth/quota refusal can only relaunch the same failing pair.
		maxAttempts = 1
	}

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
			d, err = decideRetry(deadline, c, r)
		}
		if err == errStopped {
			o.Status = 124
			attempts = append(attempts, "routing ran past the deadline")
			break
		}
		if err == nil && d.Pick != nil && !pinnedPair && !permittedTarget(c, d.Pick.Profile, d.Pick.Model, false, d.Task) {
			err = errors.New("selected model is disabled, advisor-only or unresolved")
		}
		if err == nil && d.Pick == nil {
			msg := "no next available profile"
			if r.Family != "" {
				msg += " serves family " + r.Family
			}
			err = errors.New(msg + " at the same or a lower tier")
		}
		if err != nil {
			if attempt == 0 {
				row := Row{"ts": nowSec(), "event": "preflight_rejected", "dispatch_id": dispatchID, "profile": r.Profile, "model": r.Model, "reason": err.Error()}
				if e := outcomeAppend(row); e != nil {
					reportLedgerError("outcome for "+dispatchID, e)
				}
			}
			attempts = append(attempts, err.Error())
			if o.Status == 0 {
				o.Status = 1
			}
			break
		}
		r.Domain, r.Tier = d.Task.Domain, d.Task.Tier
		if source == "" {
			source = d.Task.Source
		}
		d.Task.Source = source
		job := newID("delegate")
		startedAt := nowSec()
		if !pinnedPair && !claimProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt) {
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

			upd := Row{"outcome": "error", "failure": cf.LegacyKind, "failure_cause": string(cf.Cause), "exit_code": w.status}
			if cf.Scope != ScopeNone {
				upd["failure_scope"] = string(cf.Scope)
			}
			if cf.Phase != "" {
				upd["exec_phase"] = string(cf.Phase)
			}
			if hint := completeClassified(c, job, cf, w.usage, startedAt, upd); hint != "" {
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
		completeClassified(c, job, ClassifiedFailure{}, w.usage, startedAt, Row{"exit_code": w.status})
		return o
	}
	o.Err = strings.Join(attempts, "; ")
	return o
}

// Re-resolve current health before each attempt. Once a retry downgrades,
// that tier is the new upper bound, even if a higher tier recovers.
func decideRetry(deadline time.Time, c Config, r Request) (Decision, error) {
	for {
		d, err := decideBy(deadline, c, r)
		i := slices.Index(Tiers, r.Tier)
		if err != nil || d.Pick != nil || i <= 0 || !IsTiered(r.Domain) {
			return d, err
		}
		r.Tier = Tiers[i-1]
	}
}

var errStopped = errors.New("stopped")

// decideBy is Decide bounded by the dispatch deadline: a slow quota refresh or
// decider call never holds a dispatch past it. A caller's cancel lets routing
// finish, so the ledger records the pick the aborted worker would have run.
// Resolve itself runs on past the deadline; its result is dropped.
func decideBy(deadline time.Time, c Config, r Request) (Decision, error) {
	if deadline.IsZero() {
		return Resolve(c, r)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	type result struct {
		d   Decision
		err error
	}
	ch := make(chan result, 1)
	go func() { d, err := Resolve(c, r); ch <- result{d, err} }()
	select {
	case x := <-ch:
		return x.d, x.err
	case <-ctx.Done():
		return Decision{}, errStopped
	}
}

// Merge the worker cache defaults once, before routing. Settings may opt out
// of hooks, but must not replace the selected model or a tier binding.
func workerSettings(args []string, cwd string) ([]string, error) {
	out := slices.Clone(args)
	found := false
	for i := 0; i < len(out); i++ {
		k, v, inline := strings.Cut(out[i], "=")
		if k != "--settings" {
			continue
		}
		if !inline {
			i++
			if i == len(out) {
				return nil, errors.New("--settings needs a value")
			}
			v = out[i]
		}
		found = true
		raw := []byte(strings.TrimSpace(v))
		if len(raw) == 0 || raw[0] != '{' {
			if !filepath.IsAbs(v) {
				v = filepath.Join(cwd, v)
			}
			data, err := os.ReadFile(v)
			if err != nil {
				return nil, err
			}
			raw = data
		}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return nil, errors.New("invalid worker --settings")
		}
		env, ok := obj["env"].(map[string]any)
		if !ok && obj["env"] != nil {
			return nil, errors.New("invalid worker --settings env")
		}
		if obj["model"] != nil || obj["fallbackModel"] != nil || env["ANTHROPIC_MODEL"] != nil || env["CLAUDE_CODE_SUBAGENT_MODEL"] != nil {
			return nil, errors.New("worker --settings cannot override the routed model")
		}
		for _, alias := range modelid.TierWords {
			if env[modelid.TierEnvKey(alias)] != nil {
				return nil, errors.New("worker --settings cannot override a routed alias")
			}
		}
		if env == nil {
			env = map[string]any{}
		}
		if env[promptCacheTTLEnv] != nil && env[subagentPromptCacheTTLEnv] != nil {
			continue
		}
		for _, key := range []string{promptCacheTTLEnv, subagentPromptCacheTTLEnv} {
			if _, set := env[key]; !set {
				env[key] = dispatchCacheTTL
			}
		}
		obj["env"] = env
		merged, err := json.Marshal(obj)
		if err != nil {
			return nil, err
		}
		out[i] = string(merged)
		if inline {
			out[i] = "--settings=" + out[i]
		}
	}
	if !found {
		return append([]string{"--settings", defaultDispatchSettings}, out...), nil
	}
	return out, nil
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
	workerArgs := claudeArgs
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
