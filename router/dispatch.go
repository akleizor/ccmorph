package router

import (
	"context"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/util"
)

const (
	ExitBudgetExceeded = 20 // Local task spend reached the launch cap.
	ExitRefusal        = 21 // Explicit model or policy refusal, never retried.
	ExitTransient      = 22 // Transient failure, exhausted or unsafe to resume.
)

type launchPolicy struct {
	task                 string
	budget, remaining    float64
	explicit             bool
	retries              int
	args                 []string
	sessionFlag, session string
	jsonResult           bool
}

func dispatchPolicy(r Request) (launchPolicy, error) {
	p := launchPolicy{task: strings.TrimSpace(os.Getenv("CCMORPH_TASK")), explicit: r.BudgetUSD != ""}
	if p.task == "" && util.ValidTaskTag(r.ID) {
		p.task = r.ID
	}
	raw := r.BudgetUSD
	if !p.explicit {
		raw = strings.TrimSpace(os.Getenv("CCMORPH_BUDGET_USD"))
	}
	if raw != "" {
		usd, err := strconv.ParseFloat(raw, 64)
		if err != nil || usd < 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
			return p, fmt.Errorf("--budget / CCMORPH_BUDGET_USD requires a finite non-negative USD amount")
		}
		if usd > 0 && !util.ValidTaskTag(p.task) {
			return p, fmt.Errorf("a positive budget requires a valid CCMORPH_TASK or --id")
		}
		p.budget = usd
	}
	if !r.ResumeOnTransient {
		p.args = r.ClaudeArgs
		return p, nil
	}
	// Keep session selection separate so a continuation replaces it, never appends to it.
	for i := 0; i < len(r.ClaudeArgs); i++ {
		arg := r.ClaudeArgs[i]
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--continue", "-c", "--fork-session", "--no-session-persistence":
			return p, fmt.Errorf("--resume-on-transient conflicts with %s", flag)
		case "--output-format", "--resume", "-r", "--session-id":
			if !inline && i+1 < len(r.ClaudeArgs) {
				i++
				value = r.ClaudeArgs[i]
			}
			if flag == "--output-format" {
				if value != "json" {
					return p, fmt.Errorf("--resume-on-transient only supports --output-format json or default output")
				}
				p.jsonResult = true
			} else {
				if p.session != "" || !validSessionID(value) {
					return p, fmt.Errorf("--resume-on-transient requires a single session ID with %s", flag)
				}
				p.sessionFlag, p.session = flag, value
			}
		default:
			p.args = append(p.args, arg)
		}
	}
	return p, nil
}

func validSessionID(id string) bool {
	return util.ValidTaskTag(id) && !strings.HasPrefix(id, "-")
}

func (p *launchPolicy) check() *Outcome {
	if p.budget == 0 {
		return nil
	}
	spent, err := quota.TaskSpendUSD(p.task)
	if err != nil {
		return &Outcome{Status: 1, Err: "task_spend_unavailable: " + err.Error()}
	}
	if spent >= p.budget {
		return &Outcome{Status: ExitBudgetExceeded, Err: fmt.Sprintf("budget_exceeded task=%s spend_usd=%g budget_usd=%g", p.task, spent, p.budget)}
	}
	p.remaining = p.budget - spent
	return nil
}

// Inspect protocol errors only, never retry because a successful answer discusses an outage.
var transientError = regexp.MustCompile(`(?i)\b(?:408|429|5[0-9]{2}|rate_limit_error|rate limit exceeded|overloaded_error|network error|fetch failed|timed? out|timeout|ECONNRESET|ECONNREFUSED|ETIMEDOUT|EAI_AGAIN|unexpected EOF|connection reset by peer|connection refused|i/o timeout|deadline exceeded|request timed out|connection error)\b`)
var refusalError = regexp.MustCompile(`(?i)\b(?:policy_violation|content_policy_violation|content_filter|model_refusal|policy_refusal)\b`)

func workerFailure(c Config, w workerRun, resume bool) string {
	if w.status == 124 || w.status == 137 {
		return "timeout"
	}
	if w.status == ExitBudgetExceeded {
		return "budget_exceeded"
	}
	if w.status == ExitRefusal || w.apiError == "refusal" || w.stopReason == "refusal" || w.stopReason == "content_filter" {
		return "refusal"
	}
	text := w.answer + "\n" + w.errText
	failed := w.status != 0 || w.isError || w.apiError != ""
	if !failed && w.answer == "" && w.out != "" && strings.TrimSpace(w.errText) == "" {
		return "" // A structured result can have no plain text.
	}
	if failed || cliErrorPrefix.MatchString(text) {
		if refusalError.MatchString(text) || refusalError.MatchString(w.apiError) {
			return "refusal"
		}
		if resume && (transientError.MatchString(text) || transientError.MatchString(w.apiError) ||
			slices.Contains([]string{"rate_limit", "server_error", "overloaded"}, w.apiError)) {
			return "transient"
		}
	}
	return classifyFailure(c, text, failed, "")
}

var retryAfter = time.After

// A transient retry is another turn on this route, not an account failover.
// Once a tool ran, only a continuation can safely replace the failed turn.
func (p *launchPolicy) run(ctx context.Context, c Config, r Request, pick *Option, cwd, job string, deadline time.Time) (workerRun, string) {
	args, prompt, session := p.args, r.Prompt, p.session
	if session != "" {
		args = append(slices.Clone(p.args), p.sessionFlag, session)
	}
	// A caller's --resume names an existing session; a continuation prompt fits only a turn
	// this run actually interrupted (a tool ran) or a session id the CLI newly reported.
	resumable := false
	acted := false
	for {
		if ctx.Err() != nil {
			return workerRun{status: 124}, "timeout"
		}
		w := p.runWorker(ctx, pick, prompt, cwd, job, deadline, args, r.Progress)
		acted = acted || w.toolRan
		w.toolRan = acted
		if ctx.Err() != nil {
			return w, "timeout"
		}
		// Classify the decoded text first: JSON metadata can contain numbers like 503.
		kind := workerFailure(c, w, r.ResumeOnTransient)
		if p.jsonResult {
			w.answer = w.out
		}
		switch kind {
		case "refusal":
			w.status = ExitRefusal
		case "transient":
			w.status = ExitTransient
			if p.retries >= r.MaxRetries {
				return w, kind
			}
			if validSessionID(w.session) && w.session != session {
				session = w.session
				resumable = true
			} else if acted && session != "" {
				resumable = true
			}
			if resumable {
				args = append(slices.Clone(p.args), "--resume", session)
				prompt = "Continue from the interrupted turn without repeating completed work."
			} else if acted {
				return w, kind
			}
			select {
			case <-ctx.Done():
				return w, "timeout"
			case <-retryAfter(time.Second << min(p.retries, 5)):
				p.retries++
			}
			if stop := p.check(); stop != nil {
				return workerRun{status: stop.Status, errText: stop.Err}, "admission"
			}
			continue
		}
		return w, kind
	}
}
