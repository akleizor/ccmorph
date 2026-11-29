package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const abortedAnswer = "Error: aborted"

// WorkerEnv marks a delegated worker; the hooks leave its own Agent calls unrouted.
const WorkerEnv = "CCMORPH_ROUTER_WORKER"

type Request struct {
	Prompt                 string
	Kind, Tier             string
	Profile, Model, Effort string
	Family                 string
	ID                     string // the caller's name for this run (--id), for `router accept`
	NoDecider, Refresh     bool
	Timeout                float64           // seconds for the whole dispatch, retry included; 0 keeps router.json's
	ClaudeArgs             []string          // passed to the worker's claude before -p
	Only                   []string          // profiles this route may use; nil for any
	Keep                   func(Option) bool // when set, only options it accepts may be picked
	Deadline               time.Time         // the hook's budget: cached quota, no decider past it
}

type Decision struct {
	Pick      *Option  `json:"pick"`
	Task      Task     `json:"task"`
	Shortlist []Option `json:"shortlist"`
	Dropped   []string `json:"dropped"`
	Notes     []string `json:"notes"`
	// Shadow is the bandit's pick over every usable model, any tier or family.
	// It is recorded, never run.
	Shadow *Shadow `json:"shadow,omitempty"`
}

// Decide picks where one task runs.
func Decide(c Config, r Request) (Decision, error) {
	// The ledger writes that follow share the route's budget: a hook's own
	// deadline, else the bounded default.
	armLock(r.Deadline)
	var d Decision
	decider := c.Decider
	if r.NoDecider {
		decider = nil
	}
	if r.Kind != "" && r.Tier != "" {
		d.Task = Task{Kind: r.Kind, Tier: r.Tier, Source: "given"}
	} else {
		timeout := 10 * time.Second
		if !r.Deadline.IsZero() {
			timeout = min(timeout, time.Until(r.Deadline)/2)
		}
		var note string
		d.Task, note = Classify(r.Prompt, decider, timeout)
		if note != "" {
			d.Notes = append(d.Notes, note)
		}
		if r.Kind != "" {
			d.Task.Kind = r.Kind
		}
		if r.Tier != "" {
			d.Task.Tier, d.Task.Source = r.Tier, "given"
		}
	}
	if r.Tier == "" {
		d.Task = Capped(d.Task, c.TierCap)
	}
	if d.Task.Kind == "writing" {
		d.Task.Lang = writtenLang(r.Prompt)
	}
	if r.Profile != "" && r.Model != "" {
		// A named profile and model is the caller's choice: run it as named, past
		// every routing filter (disabled, reserved, advisor-only), or fail loudly.
		if r.Family != "" { // a family cannot narrow a pair already named; never drop it silently
			return d, fmt.Errorf("family %q cannot narrow a named profile and model; name the family or the model, not both", r.Family)
		}
		if !slices.Contains(profileNames(), r.Profile) {
			return d, fmt.Errorf("no ccmorph profile %q", r.Profile)
		}
		if r.Refresh { // the pair runs as named; the caller still asked for a live reading now
			readQuota(profileNames(), true, false)
		}
		effort := r.Effort
		if effort == "" {
			effort = Efforts[d.Task.Tier]
		}
		d.Pick = &Option{Profile: r.Profile, Model: r.Model, Effort: effort}
		d.Shortlist = []Option{*d.Pick}
		return d, nil
	}
	profiles, notes := Profiles(c, r.Refresh, !r.Deadline.IsZero(), r.Only)
	if len(profiles) == 0 {
		return d, errors.New("no ccmorph profiles")
	}
	d.Notes = append(d.Notes, notes...)
	pin := Pin{Profile: r.Profile, Model: r.Model, Effort: r.Effort, Order: c.Order}
	if only, ok := c.Only[d.Task.Tier]; ok && r.Model == "" {
		pin.Only = append([]string{}, only...) // no fallback outside them; [] allows none
	}
	labels := labeler(c, profiles, decider, r.Deadline)
	opts, dropped, err := Options(d.Task, profiles, labels, c.Kinds, nowSec(), pin)
	if err != nil {
		return d, err
	}
	opts = slices.DeleteFunc(opts, r.drops)
	d.Dropped = dropped
	d.Shortlist = Choose(opts, c.Order)
	if len(d.Shortlist) == 0 {
		return d, nil
	}
	d.Pick = &d.Shortlist[0]
	d.Shortlist = d.Shortlist[:min(8, len(d.Shortlist))]
	pin.AnyTier = true
	task := d.Task // the caller may change d after a hook stops waiting
	d.Shadow = shadowWithin(r.Deadline, func() *Shadow {
		all, _, err := Options(task, profiles, labels, c.Kinds, nowSec(), pin)
		if err != nil {
			return nil
		}
		return shadowPick(c, slices.DeleteFunc(all, r.drops), task, loadBanditStats(readBanditRows(ledgerPath())), shadowRand())
	})
	return d, nil
}

// drops is an option the request's family or keep filter rules out.
func (r Request) drops(o Option) bool {
	return r.Family != "" && o.Family != r.Family || r.Keep != nil && !r.Keep(o)
}

// shadowWithin runs the shadow picker after the real pick is made. A hook's
// route never waits for it past half of what its budget has left: the
// reservation that follows needs the rest. Without a deadline it runs inline.
func shadowWithin(deadline time.Time, pick func() *Shadow) *Shadow {
	if deadline.IsZero() {
		return pick()
	}
	ch := make(chan *Shadow, 1)
	go func() { ch <- pick() }()
	select {
	case s := <-ch:
		return s
	case <-time.After(time.Until(deadline) / 2):
		return nil
	}
}

// accountRefusal is a hard failure the account caused (quota, auth), not the model.
func accountRefusal(hard string) bool { return hard == "quota" || hard == "auth" }

func newID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "-" + hex.EncodeToString(b)
}

func reserve(id string, d Decision, brief string, extra Row) {
	row := Row{"id": id, "ts": nowSec(), "kind": d.Task.Kind, "tier": d.Task.Tier, "tier_source": d.Task.Source,
		"profile": d.Pick.Profile, "model": d.Pick.Model, "family": d.Pick.Family, "effort": d.Pick.Effort,
		"brief": brief, "outcome": nil}
	if d.Task.Lang != "" {
		row["lang"] = d.Task.Lang
	}
	if d.Shadow != nil {
		row["shadow"] = d.Shadow
	}
	for k, v := range extra {
		row[k] = v
	}
	ledgerAppend(row)
}

// Outcome is one dispatch as its caller sees it: the worker's stdout unchanged,
// the router's own account of a failure, complete()'s notes, and the exit
// status (the worker's, 124 past the deadline, 1 when no worker ran).
type Outcome struct {
	Out     string
	Err     string // "" on success
	Hints   []string
	Status  int
	Aborted bool // the caller cancelled
}

// Delegate is Dispatch as one answer string, the shape the MCP tool returns:
// the worker's answer, or "Error: ..." with the worker's words, plus the notes.
func Delegate(ctx context.Context, r Request, cwd string) string {
	o := Dispatch(ctx, r, cwd)
	switch {
	case o.Aborted:
		return abortedAnswer // the MCP caller expects this exact string, with no note
	case o.Err != "":
		return withHints("Error: "+o.Err, o.Hints)
	}
	return withHints(o.Out, o.Hints)
}

// Dispatch runs delegated work through `ccmorph run`. The request carries the
// caller's whole say — kind, tier, pins, family, decider and refresh included —
// and every one of them routes this dispatch as surely as it routes
// `dispatch --dry-run`. One deadline bounds routing and every attempt. An
// account refusal (quota, auth) is retried once at the same tier, and only when
// the worker ran no tool: a retry never repeats a side effect. The one
// transient drop that may follow an action — Claude Code's post-tool API
// Error: 500 — is answered instead by at most one same-session continuation
// (GH-1073): the same route and deadline, no replayed brief, no rerun action;
// every other failure settles as it did, nonzero. A pinned profile or model is
// retried as named, never swapped. Cancelling ctx kills the worker.
func Dispatch(ctx context.Context, r Request, cwd string) Outcome {
	fail := func(msg string) Outcome { return Outcome{Err: msg, Status: 1} }
	if strings.TrimSpace(r.Prompt) == "" {
		return fail("the router needs a non-empty prompt")
	}
	if r.Kind != "" && !slices.Contains(Kinds, r.Kind) || r.Tier != "" && Efforts[r.Tier] == "" {
		return fail("the router needs a valid kind and tier")
	}
	prompt := r.Prompt
	c, err := LoadConfig()
	if err != nil {
		return fail(ConfigPath() + ": " + err.Error())
	}
	if r.Timeout > 0 {
		c.Timeout = r.Timeout
	}
	if r.NoDecider { // no decider call at all, the result check included: a caller that judges the outcome itself asks for this
		c.Decider = nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.Timeout*float64(time.Second)))
	defer cancel()
	deadline, _ := ctx.Deadline()
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return fail("cwd is not a directory: " + cwd)
	}
	var o Outcome
	var attempts []string
	source := ""
	for range 2 {
		if ctx.Err() == context.DeadlineExceeded { // checked again before a retry's worker starts
			o.Status = 124
			attempts = append(attempts, "the deadline passed before a worker could start")
			break
		}
		d, err := decideBy(deadline, c, r)
		if err == errStopped {
			o.Status = 124
			attempts = append(attempts, "routing ran past the deadline")
			break
		}
		if err != nil {
			attempts = append(attempts, err.Error())
			o.Status = 1
			break
		}
		r.Kind, r.Tier = d.Task.Kind, d.Task.Tier
		if source == "" {
			source = d.Task.Source
		}
		d.Task.Source = source // a retry keeps who chose the tier
		if d.Pick == nil {
			miss := "no next available profile at the same tier"
			if r.Family != "" {
				miss = "no next available profile serves family " + r.Family + " at the same tier"
			}
			attempts = append(attempts, miss)
			if o.Status == 0 {
				o.Status = 1
			}
			break
		}
		job := newID("delegate")
		var caller Row
		if r.ID != "" {
			caller = Row{"caller_id": r.ID} // the caller's name for the run, so `router accept` can settle it later
		}
		reserve(job, d, prompt, caller)
		w := runWorker(ctx, d.Pick, workerInput{prompt: prompt}, cwd, job, deadline, r.ClaudeArgs)
		acted := w.toolRan
		dropped, resumed := w, false
		if ctx.Err() == nil && resumable(dropped, prompt, r.ClaudeArgs) {
			w = runWorker(ctx, d.Pick, workerInput{resumeID: dropped.stream.session}, cwd, job, deadline, nil)
			resumed = true
		}
		if ctx.Err() == context.DeadlineExceeded {
			w.status = 124
		} else if ctx.Err() != nil {
			ledgerUpdate(job, Row{"outcome": "error", "failure": "aborted", "finished": nowSec()})
			return Outcome{Aborted: true, Out: w.out, Status: 130}
		}
		if resumed && !usableContinuation(w, dropped.stream.session) && w.status == 0 {
			w.status = 1 // an exit zero that left no same-session answer is not a recovery
		}
		hard := ""
		switch {
		case w.status == 124 || w.status == 137:
			hard = "timeout"
		default:
			hard = hardFailure(w.said(), w.status != 0 || w.stream.isError, "")
		}
		if hard == "" && (w.status != 0 || w.stream.isError) {
			hard = "error" // an explicit structured error is no answer, whatever the OS said
		}
		if hard != "" && w.status == 0 {
			w.status = 1 // the caller, diagnostic and ledger must agree on a failed exit
		}
		o.Out, o.Status = w.out, w.status
		if hard != "" {
			if hint := complete(c, job, "", hard); hint != "" && !acted {
				o.Hints = append(o.Hints, hint) // after an action the retry advice is itself the harm: keep the bookkeeping, drop it
			}
			ledgerUpdate(job, Row{"outcome": "error", "failure": hard, "exit_code": w.status})
			attempts = append(attempts, fmt.Sprintf("%s/%s: %s (exit %d)", d.Pick.Profile, d.Pick.Model, hard, w.status))
			if resumed {
				if was := dropped.said(); was != "" {
					attempts = append(attempts, "the dropped attempt said:\n"+was)
				}
			}
			if last := w.said(); last != "" {
				attempts = append(attempts, "worker said:\n"+last)
			}
			if resumed || !accountRefusal(hard) || acted {
				break // the model answered, ran out of time, or acted, or the one continuation is spent: a fresh run would pay twice or repeat it
			}
			continue
		}
		if hint := complete(c, job, w.answer, ""); hint != "" {
			if acted {
				hint = "router: quality fail after tool use; review the result without rerunning the brief."
			}
			o.Hints = append(o.Hints, hint)
		}
		ledgerUpdate(job, Row{"exit_code": w.status})
		return o
	}
	if !o.Aborted {
		o.Err = strings.Join(attempts, "; ")
	}
	return o
}

var errStopped = errors.New("stopped")

// decideBy is Decide bounded by the dispatch deadline: a slow quota refresh or
// decider call never holds a dispatch past it. A caller's cancel lets routing
// finish, so the ledger records the pick the aborted worker would have run.
// Decide itself runs on past the deadline; its result is dropped.
func decideBy(deadline time.Time, c Config, r Request) (Decision, error) {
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

// withHints appends complete()'s notes to an answer: a dispatch or MCP caller
// has no PostToolUse additionalContext, so the verdict rides on the answer.
// Without a note the answer stays byte-identical.
func withHints(answer string, hints []string) string {
	if len(hints) == 0 {
		return answer
	}
	return answer + "\n" + strings.Join(hints, "\n")
}

// workerRun is one attempt: its stdout as the caller asked for it, the final
// answer within it, its stderr, its exit status, whether it ran a tool, and
// the stream's own recovery evidence.
type workerRun struct {
	out, answer, errText string
	status               int
	toolRan              bool
	stream               workerStream
}

// said is a failed worker's report to the caller: its result text, any
// independent stream error strings, and its stderr.
func (w workerRun) said() string {
	text := strings.TrimSpace(w.answer)
	if w.stream.errs != "" && w.stream.errs != text {
		text = strings.TrimSpace(text + "\n" + w.stream.errs)
	}
	return strings.TrimSpace(text + "\n" + w.errText)
}

// workerStream is what a streamed worker's output proves: the answer for the
// caller, whether any tool ran, and whether the stream is the one transient
// drop a same-session continuation may recover (GH-1073) — a completed tool
// action followed by Claude Code's API Error: 500. bad vetoes recovery for
// malformed or misordered events, unknown, repeated or failed tool results,
// and missing or conflicting session ids. session is the
// canonical id system/init named and every evidence event kept, "" unless one
// did; toolRan is tracked apart from the proof, so broken metadata can never
// talk a later dispatch into replaying an action it saw.
type workerStream struct {
	ok        bool
	answer    string
	hasResult bool
	isError   bool
	errs      string
	toolRan   bool
	session   string
	bad       bool
	safe500   bool
}

// workerInput is what one worker launch receives: a fresh brief, or the
// answer-only continuation of the session it names (GH-1073). Both modes
// share the route, cwd, job identity and deadline; only the words and the
// claude arguments differ.
type workerInput struct {
	prompt   string
	resumeID string // when set: continue this session, do not submit a brief
}

// continuationPrompt is the whole brief of a same-session continuation: it
// replays none of the original words and asks for no new action, only the
// answer the dropped stream never printed.
const continuationPrompt = "Continue from the last completed tool result without repeating any completed action."

// runWorker runs one attempt in its own process group, killed whole on timeout,
// cancel or exit: ccmorph can leave children behind. A caller's CCMORPH_TASK
// stays the worker's, so its spend lands on the caller's tag; CCMORPH_DEADLINE
// tells the worker when it is killed, in epoch seconds. Unless the caller chose
// an output format, the worker streams JSON so the router sees every tool call,
// and the caller gets the final answer alone, as plain -p prints it. A
// continuation is router-owned through and through: only a validated session
// id reaches its argv, the session answers without means to act — built-in
// tools, MCP servers, slash commands and hooks are off — the caller's claude
// arguments are not forwarded into it, and a context already past its
// deadline or cancelled never spawns it.
func runWorker(ctx context.Context, pick *Option, in workerInput, cwd, job string, deadline time.Time, claudeArgs []string) workerRun {
	argv := []string{"run", pick.Profile, "--model", pick.Model, "--", "--effort", pick.Effort}
	stream := true
	switch {
	case in.resumeID != "":
		if ctx.Err() != nil || !canonicalID.MatchString(in.resumeID) {
			return workerRun{errText: "the continuation may not start", status: 1}
		}
		argv = append(argv, "--output-format", "stream-json", "--verbose",
			"--resume", in.resumeID,
			"--tools", "",
			"--strict-mcp-config",
			"--disable-slash-commands",
			"--settings", `{"disableAllHooks":true}`,
			"-p", continuationPrompt)
	default:
		stream = !slices.ContainsFunc(claudeArgs, func(a string) bool { return a == "--output-format" || strings.HasPrefix(a, "--output-format=") })
		if stream {
			argv = append(argv, "--output-format", "stream-json", "--verbose")
		}
		argv = append(append(argv, claudeArgs...), "-p", in.prompt)
	}
	cmd := exec.Command("ccmorph", argv...)
	cmd.Dir = cwd
	task := os.Getenv("CCMORPH_TASK")
	if task == "" {
		task = job
	}
	cmd.Env = append(os.Environ(), "CCMORPH_TASK="+task, WorkerEnv+"=1", fmt.Sprintf("CCMORPH_DEADLINE=%d", deadline.Unix()))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		return workerRun{errText: err.Error(), status: 1}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	w := workerRun{}
	select {
	case err := <-done:
		if ee, ok := err.(*exec.ExitError); ok {
			w.status = ee.ExitCode()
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
	w.stream = readStream(w.out)
	w.toolRan = w.stream.toolRan
	if w.stream.ok {
		w.out, w.answer = w.stream.answer, w.stream.answer
	}
	return w
}

var (
	// canonicalID is the session id shape Claude Code names on init; nothing
	// else is an id a continuation may address, and nothing that could read
	// as a flag may reach the worker's argv.
	canonicalID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// apiError500 is Claude Code's own line for a gateway 500; the non-digit
	// boundary keeps a 5002 from reading as one.
	apiError500 = regexp.MustCompile(`^API Error: 500(\D|$)`)
)

// observedToolUse reads only the tags needed to bar a fresh replay. A field
// used by the recovery proof (or a malformed sibling block) must not hide an
// otherwise readable tool call. This is not evidence that the tool completed.
func observedToolUse(line []byte) bool {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Content []json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type != "assistant" {
		return false
	}
	for _, raw := range ev.Message.Content {
		var block struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &block) == nil && block.Type == "tool_use" {
			return true
		}
	}
	return false
}

// readStream keeps the original stream view (answer, tool use, recognition)
// independent of the recovery proof. Recovery metadata can veto a continuation
// but cannot erase an answer or a tool call. The proof requires init before
// assistant/user/result events and exactly one terminal result.
func readStream(raw string) workerStream {
	s := workerStream{}
	open, answered := map[string]bool{}, map[string]bool{}
	tools, init, first, conflict := 0, "", "", false
	sawInit, ended, explicitDrop := false, false, false
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if ended {
			s.bad = true // nothing, including another result, may follow a terminal result
		}
		b := []byte(line)
		var ev struct {
			Type    string `json:"type"`
			Result  string `json:"result"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		readable := json.Unmarshal(b, &ev) == nil && ev.Type != ""
		if !readable {
			s.bad = true
			s.toolRan = s.toolRan || observedToolUse(b)
			// Recover only the event tag, not an answer, from a malformed
			// view. A result's failure status does not depend on its payload.
			var tag struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(b, &tag) != nil || tag.Type != "result" {
				continue
			}
			ev.Type, ev.Result = tag.Type, ""
		}
		s.ok = true
		switch ev.Type {
		case "assistant":
			for _, block := range ev.Message.Content {
				s.toolRan = s.toolRan || block.Type == "tool_use"
			}
		case "result":
			ended = true
			s.hasResult = true
			s.answer = ev.Result
			var status struct {
				IsError *bool    `json:"is_error"`
				Errors  []string `json:"errors"`
			}
			statusOK := json.Unmarshal(b, &status) == nil
			if !statusOK {
				s.bad = true
			}
			explicitError := status.IsError != nil && *status.IsError
			// A failed result is not necessarily the verified gateway drop.
			// A competing error list disqualifies recovery even with the flag.
			s.isError = !readable || !statusOK || explicitError || len(status.Errors) > 0
			s.errs = strings.Join(status.Errors, "; ")
			explicitDrop = statusOK && explicitError && len(status.Errors) == 0
		}

		var proof struct {
			Subtype   string `json:"subtype"`
			SessionID string `json:"session_id"`
			Message   struct {
				Content []struct {
					Type      string `json:"type"`
					ID        string `json:"id"`
					ToolUseID string `json:"tool_use_id"`
					IsError   bool   `json:"is_error"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(b, &proof) != nil {
			s.bad = true
			continue
		}
		if proof.SessionID != "" {
			if first == "" {
				first = proof.SessionID
			} else if first != proof.SessionID {
				conflict = true // two sessions in one stream: whose history would a continuation open?
				s.bad = true
			}
		}
		switch ev.Type {
		case "system":
			if proof.Subtype == "init" {
				if sawInit {
					s.bad = true
				}
				sawInit = true
				init = proof.SessionID
			}
		case "assistant", "user", "result":
			if !sawInit || proof.SessionID == "" {
				s.bad = true // evidence must follow init and name the session
			}
		}
		switch ev.Type {
		case "assistant":
			for _, b := range proof.Message.Content {
				if b.Type != "tool_use" {
					continue
				}
				if b.ID == "" || open[b.ID] || answered[b.ID] {
					s.bad = true // an unnamed or repeated call: nothing later can prove its end
					continue
				}
				open[b.ID] = true
				tools++
			}
		case "user":
			for _, b := range proof.Message.Content {
				if b.Type != "tool_result" {
					continue
				}
				// results match calls by tool_use_id, never by order
				if !open[b.ToolUseID] || answered[b.ToolUseID] || b.IsError {
					s.bad = true // unknown, repeated or failed: no completed action to continue from
					continue
				}
				delete(open, b.ToolUseID)
				answered[b.ToolUseID] = true
			}
		}
	}
	if !ended || len(open) > 0 {
		s.bad = true // no terminal result or a tool whose completion is unproven
	}
	if canonicalID.MatchString(init) && !conflict && first == init {
		s.session = init
	}
	s.safe500 = s.ok && !s.bad && s.hasResult && explicitDrop && tools > 0 &&
		s.session != "" && apiError500.MatchString(s.answer)
	return s
}

// resumable is the one drop a same-session continuation may recover (GH-1073):
// the verified post-tool gateway 500 — which carries its own explicit error
// flag — exiting as Claude Code exits (1, or 0 under that flag), on the
// router's own stream (no caller claude arguments to honor or to guess
// through), with a brief that is not itself the fixed continuation words.
func resumable(w workerRun, prompt string, claudeArgs []string) bool {
	return w.stream.safe500 && (w.status == 0 || w.status == 1) &&
		len(claudeArgs) == 0 && strings.TrimSpace(prompt) != continuationPrompt
}

// usableContinuation counts a continuation's answer: the same session, exit
// zero, a real result with no error flag, a tool call of none its own, and no
// evidence a continuation could not be trusted onto.
func usableContinuation(w workerRun, session string) bool {
	s := w.stream
	return w.status == 0 && s.ok && !s.bad && s.hasResult && !s.isError &&
		strings.TrimSpace(s.answer) != "" && s.session == session && !s.toolRan
}

var (
	failurePatterns = []struct {
		kind string
		re   *regexp.Regexp
	}{
		{"quota", regexp.MustCompile(`(?i)\b(quota|rate.?limit|usage limit|429)\b`)},
		// The bare word "auth" is a refusal only beside failed/required, the
		// context errorOpening names below: Claude Code prints a routine startup
		// warning naming an "auth source" on every run, and its lone word would
		// otherwise hide the real failure (a gateway 500, a TLS timeout) behind auth.
		{"auth", regexp.MustCompile(`(?i)\b(authentication|authorization|unauthorized|forbidden|401|403)\b|\bauth\s+(?:failed|required)\b`)},
		{"timeout", regexp.MustCompile(`(?i)\b(timed?\s*out|timeout|deadline exceeded)\b`)},
	}
	errorOpening = regexp.MustCompile(`(?i)^\s*(?:(?:api )?(?:error|failed)\s*:|(?:quota|rate.?limit|usage limit) (?:exceeded|reached)|` +
		`(?:auth(?:entication|orization)?) (?:failed|required)|unauthorized\b|forbidden\b|(?:request )?(?:timed?\s*out|timeout)\b)`)
)

// hardFailure names a failed run: quota and auth are the account's refusal,
// anything else one model's failure. "" is a real answer.
func hardFailure(text string, isError bool, status string) string {
	isError = isError || errorOpening.MatchString(text)
	for _, p := range failurePatterns {
		if p.re.MatchString(status) || isError && p.re.MatchString(text) {
			return p.kind
		}
	}
	if strings.TrimSpace(text) == "" {
		return "empty"
	}
	return ""
}

// complete settles a route's outcome and returns a hint for the caller, if any.
func complete(c Config, id, text, hard string) string {
	var row Row
	for _, r := range readRows(ledgerPath()) {
		if r.matches(id) {
			row = r
			break
		}
	}
	if row == nil || row["outcome"] != nil {
		return ""
	}
	profile, model := fmt.Sprint(row["profile"]), fmt.Sprint(row["model"])
	now := nowSec()
	var ps []Profile
	if accountRefusal(hard) {
		ps, _ = Profiles(c, false, true, []string{profile})
	}
	// Only a subscription's refusal is the account's: a gateway's 403 or 429 names
	// the one upstream behind that model, and its other models still answer.
	// A row sent through the edge or the agent proxy records the pick before anything
	// served it: a quota or auth refusal may be the session's own account's, so no
	// pause lands on the picked profile. A timeout or empty answer is still the
	// picked model's and backs it off below.
	if accountRefusal(hard) && (row["edge"] != nil || row["proxy"] != nil) {
		ledgerUpdate(id, Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s failed after %s; retry the same brief at the same tier.", profile, model, hard)
	}
	if hard != "" && !(len(ps) == 1 && ps[0].Class == "subscription") {
		// One broken model must not pause its siblings; an error is retried, not a verdict.
		markUnavailable(profile+"/"+model, now+modelBackoff)
		ledgerUpdate(id, Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s/%s backed off after %s; retry the same brief at the same tier.", profile, model, hard)
	}
	if hard != "" {
		until := now + windowLength["5h"]
		tightest := math.Inf(1)
		for _, p := range ps {
			for _, w := range p.Windows {
				if pace := 1 - (w.ResetsAt-now)/w.Length - w.Used; w.ResetsAt > now && pace < tightest {
					tightest, until = pace, w.ResetsAt
				}
			}
		}
		markUnavailable(profile, until)
		ledgerUpdate(id, Row{"outcome": hard, "finished": now})
		return fmt.Sprintf("router: %s unavailable until reset after %s; retry the same brief at the same tier on the next profile.", profile, hard)
	}
	verdict := ""
	if c.Decider != nil {
		verdict = checkResult(c.Decider, fmt.Sprint(row["brief"]), text)
	}
	outcome := "completed"
	if verdict == "wrong" {
		outcome = "quality_fail"
	}
	settled := Row{"outcome": outcome, "quality": nil, "finished": now}
	if verdict != "" {
		settled["verdict"], settled["evidence"] = verdict, "decider"
		if verdict != "format" { // a format problem says nothing about whether the work was right
			settled["quality"] = verdict == "pass"
		}
	}
	ledgerUpdate(id, settled)
	if outcome == "completed" {
		return ""
	}
	if row["escalated"] == true {
		return "router: quality failed after the one escalation; return the failure to the main agent."
	}
	lang, _ := row["lang"].(string)
	families := familyOrder(c.Kinds, fmt.Sprint(row["kind"]), lang)
	if len(families) == 0 {
		return fmt.Sprintf("router: quality fail; %s has no rank-1 family configured. Return to the main agent.", row["kind"])
	}
	return fmt.Sprintf("router: quality fail. Escalate once: rerun the same %s brief at top tier on family %s. "+
		"If this was already the escalation, return the failure to the main agent.", row["kind"], families[0])
}
