package router

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
)

type job struct {
	Request
	cwd, id, budget string
	args            []string
}

var faults = []struct {
	kind  string
	match *regexp.Regexp
}{
	{"refused", regexp.MustCompile(`(?i)policy_violation|content_filter|model_refusal|policy_refusal`)},
	{"effort", regexp.MustCompile(`(?i)(unsupported|invalid|not support).*effort|effort.*(unsupported|not supported)`)},
	{"model", regexp.MustCompile(`(?i)model_not_found|unknown model|model.*(not found|not available|does not exist|unsupported)`)},
	{"auth", regexp.MustCompile(`(?i)\b401\b|authentication_error|invalid api key|not signed in`)},
	{"balance", regexp.MustCompile(`(?i)insufficient.*(balance|credit)|credit balance`)},
	{"quota", regexp.MustCompile(`(?i)\b429\b|rate.limit|quota exceeded`)},
	{"transient", regexp.MustCompile(`(?i)\b(408|5\d\d|timeout|ECONNRESET|ETIMEDOUT)\b|overloaded|connection reset|timed out`)},
}

func failure(text string) string {
	if shim.BalanceExhaustedText(text) {
		return "balance"
	}
	for _, f := range faults {
		if f.match.MatchString(text) {
			return f.kind
		}
	}
	return "request"
}

type streamEvent struct {
	Type, Result string
	Error        any
	IsError      bool `json:"is_error"`
	Turns        *int `json:"num_turns"`
	Usage        *usage
	Message      struct {
		Model   string `json:"model"`
		Content []struct{ Type string }
	} `json:"message"`
}

// Child arguments are data, never a second routing interface. Only forward
// worker options whose arity and effect are known, not arbitrary settings.
func child(args []string) ([]string, string, error) {
	var out []string
	format := "text"
	for len(args) > 0 {
		k, v, inline := strings.Cut(args[0], "=")
		args = args[1:]
		switch k {
		case "--verbose", "--no-session-persistence", "--strict-mcp-config":
			if !inline {
				out = append(out, k)
				continue
			}
		case "--mcp-config", "--allowedTools", "--disallowedTools", "--tools", "--permission-mode", "--max-turns", "--json-schema", "--append-system-prompt", "--output-format", "--session-id", "--resume", "-r":
			if !inline && len(args) > 0 {
				v, args = args[0], args[1:]
			}
			if v != "" && !strings.HasPrefix(v, "-") {
				if k == "--output-format" {
					format = v
				} else {
					out = append(out, k, v)
				}
				continue
			}
		}
		return nil, "", fmt.Errorf("unsupported worker argument %s", k)
	}
	return out, format, nil
}
func Dispatch(c Config, j job, out, stderr io.Writer) int {
	cwd := cmp.Or(j.cwd, ".")
	if !paths.IsDir(cwd) {
		fmt.Fprintln(stderr, "invalid working directory")
		return 2
	}
	args, format, err := child(j.args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	task := cmp.Or(os.Getenv("CCMORPH_TASK"), j.id)
	budget, err := strconv.ParseFloat(cmp.Or(j.budget, os.Getenv("CCMORPH_BUDGET_USD"), "0"), 64)
	if err != nil || budget < 0 || math.IsNaN(budget) || math.IsInf(budget, 0) || budget > 0 && !util.ValidTaskTag(task) {
		fmt.Fprintln(stderr, "invalid task budget or task tag")
		return 2
	}
	id := cmp.Or(j.id, agentproxy.NewPinMarker())
	ctx := context.Background()
	deadline, _ := strconv.ParseInt(os.Getenv("CCMORPH_DEADLINE"), 10, 64)
	if c.Timeout > 0 {
		limit := time.Now().Add(time.Duration(c.Timeout * 1e9)).Unix()
		if deadline == 0 || limit < deadline {
			deadline = limit
		}
	}
	if deadline > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(deadline, 0))
		defer cancel()
	}
	j.exclude = make(map[string]bool)
	for attempt := 1; ; attempt++ {
		d, err := Resolve(c, &j.Request)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 3
		}
		o := d.Pick
		env := append(os.Environ(), WorkerEnv+"=1", "CCMORPH_TASK="+cmp.Or(task, id), fmt.Sprintf("CCMORPH_BUDGET_USD=%g", budget))
		if budget > 0 {
			spent, err := quota.TaskSpendUSD(task)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if spent >= budget {
				fmt.Fprintln(stderr, "budget_exceeded")
				return 20
			}
			env = append(env, fmt.Sprintf("CCMORPH_BUDGET_REMAINING_USD=%g", budget-spent))
		}
		settings := `{"disableAllHooks":true,"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m","CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL":"5m"}}`
		argv := []string{"run", o.Profile, "--model", o.Model, "--", "--effort", o.Effort, "--strict-mcp-config", "--settings", settings, "--output-format", "stream-json", "--verbose"}
		cmd := exec.CommandContext(ctx, "ccmorph", append(append(argv, args...), "-p")...)
		var log bytes.Buffer
		cmd.Env, cmd.Dir, cmd.Stdin, cmd.Stderr = env, cwd, strings.NewReader(j.prompt), &log
		v := d.start(id, attempt)
		raw, runErr := cmd.Output()
		var result streamEvent
		var final []byte
		active := false
		for line := range bytes.Lines(raw) {
			var ev streamEvent
			if json.Unmarshal(line, &ev) != nil {
				active = true
				continue
			}
			if ev.Type == "result" {
				result, final = ev, line
			}
			if ev.Type == "assistant" && ev.Message.Model != util.SyntheticModel || slices.ContainsFunc(ev.Message.Content, func(b struct{ Type string }) bool { return b.Type == "tool_use" }) {
				active = true
			}
		}
		if result.Usage != nil {
			v.usage = *result.Usage
		}
		v.End = time.Now().Unix()
		if runErr != nil || result.IsError {
			v.Failure = failure(fmt.Sprint(log.String(), result.Result, result.Error))
			if ctx.Err() != nil {
				v.Failure = "aborted"
			}
			v.Preflight = !active && result.Turns != nil && *result.Turns == 0 && result.Usage != nil && v.usage == (usage{})
		}
		if err := changeState(v.End, v.settle); err != nil {
			fmt.Fprintln(stderr, err)
		}
		if ctx.Err() != nil {
			return 124
		}
		w := p.runWorker(ctx, pick, prompt, cwd, job, deadline, args, r.Progress)
		acted = acted || w.toolRan
		w.toolRan = acted
		if ctx.Err() != nil {
			return w, ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: workerExecPhase(w, w.answer+"\n"+w.errText), LegacyKind: "timeout"}
		}
		// Classify the decoded text first: JSON metadata can contain numbers like 503.
		cf := classifyWorkerFailure(c, w, r.ResumeOnTransient)
		if p.jsonResult {
			w.answer = w.out
		}
		switch cf.Cause {
		case CauseBudgetExceeded:
			w.status = ExitBudgetExceeded
		case CauseRefusal:
			w.status = ExitRefusal
		case CauseTransient:
			w.status = ExitTransient
			if p.retries >= r.MaxRetries {
				return w, cf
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
				return w, cf
			}
			select {
			case <-ctx.Done():
				return w, ClassifiedFailure{Cause: CauseTimeout, Scope: ScopeModel, Phase: cf.Phase, LegacyKind: "timeout"}
			case <-retryAfter(time.Second << min(p.retries, 5)):
				p.retries++
			}
			if stop := p.check(); stop != nil {
				return workerRun{status: stop.Status, errText: stop.Err}, ClassifiedFailure{Cause: "admission", Scope: ScopeNone, Phase: cf.Phase, LegacyKind: "admission"}
			}
			continue
		}
		stderr.Write(log.Bytes())
		switch {
		case format == "stream-json" || final == nil:
			out.Write(raw)
		case format == "json":
			out.Write(final)
		default:
			fmt.Fprintln(out, result.Result)
		}
		if v.Failure == "refused" {
			return 21
		}
		if runErr != nil && cmd.ProcessState != nil {
			return cmd.ProcessState.ExitCode()
		}
		if runErr != nil || result.IsError {
			return 1
		}
		return 0
	}
}
