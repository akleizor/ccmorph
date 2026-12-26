package router

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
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
	// Ledger writes share the route's budget: a hook's deadline or the bounded default.
	armLock(r.Deadline)
	var d Decision
	if err := r.validateDomainTier(); err != nil {
		return d, err
	}
	decider, classifier := c.Decider, c.Classifier
	if r.NoDecider || r.Profile != "" && r.Model != "" {
		decider, classifier = nil, nil
	}
	d.Task = Task{Domain: r.Domain, Tier: r.Tier, Source: "given"}
	if r.Domain == "" || (r.Tier == "" && IsTiered(r.Domain)) {
		timeout := 10 * time.Second
		if !r.Deadline.IsZero() {
			timeout = min(timeout, time.Until(r.Deadline)/2)
		}
		t, note := classifyTask(r.Prompt, decider, classifier, timeout)
		if note != "" {
			d.Notes = append(d.Notes, note)
			return d, errors.New(note)
		}
		if r.Domain != "" {
			t.Domain = r.Domain
		}
		if r.Tier != "" {
			t.Tier, t.Source = r.Tier, "given"
		}
		d.Task = t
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
		// A named profile and model is the caller's choice: run it past routing filters or fail loudly.
		if r.Family != "" {
			return d, fmt.Errorf("family %q cannot narrow a named profile and model; name the family or the model, not both", r.Family)
		}
		if r.Refresh && knownRouterProfile(r.Profile) {
			readQuota(profileNames(), true, false)
		}
		conf, pool, err := checkExplicitPin(c, r.Profile, r.Model)
		if err != nil {
			return d, err
		}
		effort := cmp.Or(r.Effort, defaultEffort(d.Task))
		d.Pick = &Option{Profile: conf, Pool: pool, Model: r.Model, Effort: effort}
		d.Shortlist = []Option{*d.Pick}
		return d, nil
	}
	profiles, notes := Profiles(c, r.Refresh, !r.Deadline.IsZero(), r.Only)
	if len(profiles) == 0 {
		return d, errors.New("no ccmorph profiles")
	}
	d.Notes = append(d.Notes, notes...)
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
	opts = slices.DeleteFunc(opts, func(o Option) bool {
		return r.Family != "" && o.Family != r.Family || r.Keep != nil && !r.Keep(o)
	})
	markCold(r.Home, r.HomeModel, opts)
	d.Dropped = dropped
	d.ranked = rankCandidates(d.Task, opts, c, pin, banditStatsFor(ledgerPath()))
	if len(d.ranked) > 0 {
		d.Pick = &d.ranked[0]
		d.Shortlist = d.ranked[:min(8, len(d.ranked))]
	}
	return d, nil
}

func hasHan(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// taskPin is what the caller or config fixed for this task. An explicit empty
// only-list is kept ([] allows no model, nil allows any), and a named model
// ignores the tier's list. Resolve and status previews share this helper.
func taskPin(c Config, t Task, r Request) Pin {
	var index *benchmarkIndex
	if r.Model == "" && benchmarkMetric(t) != "" {
		index = loadBenchmarksForDeadline(c, r.Refresh, r.Deadline)
	}
	return index.taskPin(c, t, r)
}

func (index *benchmarkIndex) taskPin(c Config, t Task, r Request) Pin {
	pin := Pin{Profile: r.Profile, Model: r.Model, Effort: r.Effort, Order: c.Order}
	if r.Model == "" {
		if only, ok := c.Only[t.Tier]; ok {
			pin.Only = append([]string{}, only...)
		}
		if pin.Only == nil {
			pin.floor = index.floor(c, t, r)
		}
	}
	return pin
}

// accountRefusal is a hard failure the account caused (quota, auth), not the model.
func accountRefusal(hard string) bool { return hard == "quota" || hard == "auth" }

func newID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%x", prefix, b)
}

func capBrief(s string) string {
	const maxStoredBrief = 2048
	if len(s) <= maxStoredBrief {
		return s
	}
	// Back up to a valid UTF-8 rune boundary so multibyte text is never split.
	n := maxStoredBrief
	for n > 0 && !utf8.RuneStart(s[n]) {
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

// Dispatch runs delegated work through `ccmorph run`. One deadline bounds
// routing and every attempt. Pre-tool failover retries at the same or a lower
// tier; a pinned pair is never swapped. Opt-in transient retries stay on the
// selected route. Cancelling ctx kills the worker.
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
	c, err := LoadConfig()
	if err != nil {
		return fail(ConfigPath() + ": " + err.Error())
	}
	if r.NoDecider {
		c.Decider, c.Classifier = nil, nil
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
	if policy.args, err = workerSettings(policy.args, cwd); err != nil {
		return Outcome{Status: 2, Err: err.Error()}
	}

	var o Outcome
	var attempts []string
	prompt, source := r.Prompt, ""
	pinnedPair := r.Profile != "" && r.Model != ""
	dispatchID := newID("dispatch")
	maxAttempts := 3
	if pinnedPair {
		// Resolve always returns the exact pinned pair; retrying can only relaunch it.
		maxAttempts = 1
	}

	for attempt := range maxAttempts {
		if ctx.Err() == context.DeadlineExceeded {
			o.Status = 124
			attempts = append(attempts, "the deadline passed before a worker could start")
			break
		}
		if stop := policy.check(); stop != nil {
			return *stop
		}
		var d Decision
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
			break
		}
		r.Domain, r.Tier = d.Task.Domain, d.Task.Tier
		if source == "" {
			source = d.Task.Source
		}
		d.Task.Source = source
		job, startedAt := newID("delegate"), nowSec()
		if !pinnedPair && !claimProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt) {
			if attempt+1 < maxAttempts {
				continue
			}
			attempts = append(attempts, fmt.Sprintf("%s/%s: probe already in flight", d.Pick.Profile, d.Pick.Model))
			break
		}
		extra := Row{"ts": startedAt, "dispatch_id": dispatchID, "attempt": attempt + 1}
		if r.ID != "" {
			extra["caller_id"] = r.ID
		}
		reserve(job, d, prompt, extra)
		w, cf := policy.run(ctx, c, r, d.Pick, cwd, job, deadline)
		if ctx.Err() == context.DeadlineExceeded {
			w.status = 124
			cf = ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: cf.Phase, LegacyKind: "timeout"}
		} else if ctx.Err() != nil {
			releaseProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt)
			updateLedger(job, Row{"outcome": "error", "failure": "aborted", "finished": nowSec()})
			return Outcome{Aborted: true, Out: w.out, Status: 130}
		}
		o.Out, o.Status = w.out, w.status
		if cf.Cause == CauseNone {
			completeClassified(c, job, ClassifiedFailure{}, w.usage, startedAt, Row{"exit_code": w.status})
			return o
		}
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
		if !pinnedPair && cf.Failover && cf.Phase != PhaseStarted && !w.toolRan {
			continue
		}
		break
	}
	if o.Status == 0 {
		o.Status = 1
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

// decideBy bounds Resolve by deadline. A caller's cancel lets routing finish
// so the ledger records the pick; past deadline the late result is dropped.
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

// Merge worker cache defaults once before routing. Settings may opt out of
// hooks, but must not replace the selected model or a tier binding.
func workerSettings(args []string, cwd string) ([]string, error) {
	out := slices.Clone(args)
	found := false
	for i := 0; i < len(out); i++ {
		k, v, inline := strings.Cut(out[i], "=")
		if k != "--settings" {
			continue
		}
		if !inline {
			if i++; i == len(out) {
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
			var err error
			if raw, err = os.ReadFile(v); err != nil {
				return nil, err
			}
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

// workerRun is one attempt's stdout, final answer, stderr, exit status, and tool activity.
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
// cancel or exit. Default output and transient retries use stream-json to
// observe tool calls; JSON callers receive only the final result line.
func (p *launchPolicy) runWorker(ctx context.Context, pick *Option, prompt, cwd, job string, deadline time.Time, claudeArgs []string, progress io.Writer) workerRun {
	argv := []string{"run", pick.Profile, "--model", pick.Model, "--", "--effort", pick.Effort}
	if !slices.Contains(claudeArgs, "--strict-mcp-config") {
		argv = append(argv, "--strict-mcp-config")
	}
	stream := !slices.ContainsFunc(claudeArgs, func(a string) bool {
		return a == "--output-format" || strings.HasPrefix(a, "--output-format=")
	})
	if stream {
		argv = append(argv, "--output-format", "stream-json", "--verbose")
	}
	cmd := exec.Command("ccmorph", append(append(argv, claudeArgs...), "-p", prompt)...)
	cmd.Dir = cwd
	task := p.task
	if task == "" {
		task = job
	}
	setEnv := map[string]string{"CCMORPH_TASK": task, WorkerEnv: "1"}
	if p.budget > 0 || p.explicit {
		setEnv["CCMORPH_BUDGET_USD"] = strconv.FormatFloat(p.budget, 'f', -1, 64)
	}
	if p.budget > 0 {
		setEnv["CCMORPH_BUDGET_REMAINING_USD"] = strconv.FormatFloat(p.remaining, 'f', -1, 64)
	}
	if !deadline.IsZero() {
		setEnv["CCMORPH_DEADLINE"] = strconv.FormatInt(deadline.Unix(), 10)
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		_, drop := setEnv[k]
		return drop || k == "CCMORPH_DEADLINE" || k == "CCMORPH_BUDGET_REMAINING_USD"
	})
	for k, v := range setEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out, errb strings.Builder
	cmd.Stderr = &errb
	var pipe io.ReadCloser
	if stream {
		var err error
		if pipe, err = cmd.StdoutPipe(); err != nil {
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
	go func() {
		if pipe != nil {
			rd := bufio.NewReader(pipe)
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
		}
		done <- cmd.Wait()
	}()
	status := 0
	select {
	case err := <-done:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if status = ee.ExitCode(); status < 0 {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					status = 128 + int(ws.Signal())
				} else {
					status = 1
				}
			}
		} else if err != nil {
			status = 1
		}
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		status = 124
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if !stream {
		return workerRun{out: out.String(), answer: out.String(), errText: errb.String(), status: status, toolRan: true}
	}
	w := sr.w
	if w.streamParsed {
		w.out = w.answer
	} else {
		w.out, w.answer = out.String(), out.String()
	}
	w.status, w.errText = status, errb.String()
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

// An error may be a worker code or a provider error object; unfamiliar shapes
// must not discard the event's session, tool calls or final answer.
func (ev streamEvent) errorCode() string {
	var code string
	if len(ev.Error) == 0 || json.Unmarshal(ev.Error, &code) == nil {
		return code
	}
	var provider struct{ Type, Code string }
	if json.Unmarshal(ev.Error, &provider) == nil {
		return strings.TrimSpace(provider.Type + " " + provider.Code)
	}
	return ""
}

// streamReader parses Claude Code's stream-json lines in a single pass.
type streamReader struct {
	w          workerRun
	resultLine string
	turns      int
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

func (sr *streamReader) feed(line string, progress io.Writer, start time.Time) {
	var ev streamEvent
	if json.Unmarshal([]byte(line), &ev) != nil || ev.Type == "" {
		return
	}
	sr.w.streamParsed = true
	if ev.Session != "" {
		sr.w.session = ev.Session
	}
	switch ev.Type {
	case "assistant":
		sr.turns++
		sr.w.stopReason, sr.w.apiError = ev.Message.StopReason, ev.errorCode()
		var tools []string
		textChars, thinking := 0, false
		for _, b := range ev.Message.Content {
			switch b.Type {
			case "tool_use":
				sr.w.toolRan = true
				if b.Name != "" && !slices.Contains(tools, b.Name) {
					tools = append(tools, b.Name)
				}
			case "text":
				textChars += utf8.RuneCountInString(b.Text)
			case "thinking":
				thinking = true
			}
		}
		// Synthetic turns on pre-inference API errors must not count as real inference.
		if ev.Message.Model != util.SyntheticModel && (sr.w.apiError == "" || len(tools) > 0) {
			sr.w.realTurns++
		}
		if progress == nil {
			return
		}
		var detail string
		switch {
		case len(tools) > 0:
			detail = strings.Join(tools, ", ")
		case textChars > 0:
			detail = fmt.Sprintf("text (%d chars)", textChars)
		case thinking:
			detail = "thinking"
		}
		if detail != "" {
			fmt.Fprintf(progress, "ccmorph: router: [%s] turn %d: %s\n", formatElapsed(time.Since(start)), sr.turns, detail)
		}
	case "result":
		sr.w.usage, sr.w.isError, sr.w.answer, sr.resultLine = ev.Usage, ev.IsError, ev.Result, line
		if ev.StopReason != "" {
			sr.w.stopReason = ev.StopReason
		}
		if code := ev.errorCode(); code != "" {
			sr.w.apiError = code
		}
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
	r := Row{"in_tok": u.In, "cache_read": u.CacheRead, "cache_write": u.CacheWrite, "out_tok": u.Out}
	if model != "" {
		if cost, ok := shim.CachedOwnedPriceBook("").EstimateTokens(model, u.In, u.CacheRead, u.CacheWrite, u.Out); ok {
			r["cost"] = math.Round(cost*1e6) / 1e6
		}
	}
	return r
}
