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
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/quota"
	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/paths"
	"github.com/akleizor/ccmorph/util/wire"
)

type job struct {
	req             Request
	cwd, id, budget string
	args            []string
}

var prelaunchErr = regexp.MustCompile(`(?m)^\s*ccmorph:\s+`)

var faults = []struct {
	kind  string
	match *regexp.Regexp
}{
	{"budget_exceeded", regexp.MustCompile(`(?i)ccmorph refused this request locally|nothing was sent to the provider`)},
	{"refused", regexp.MustCompile(`(?i)policy_violation|content_filter|model_refusal|policy_refusal|\bfrontier_llm\b|can['’]t help with this`)},
	{"effort", regexp.MustCompile(`(?i)(unsupported|invalid|not support).*effort|effort.*(unsupported|not supported)`)},
	{"model", regexp.MustCompile(`(?i)model_not_found|unknown model|model.*(not found|not available|does not exist|unsupported)`)},
	{"auth", regexp.MustCompile(`(?i)\b401\b|authentication_error|invalid api key|not signed in`)},
	{"balance", regexp.MustCompile(`(?i)insufficient.*(balance|credit)|credit balance`)},
	{"quota", regexp.MustCompile(`(?i)\b429\b|rate.limit|quota exceeded`)},
	{"transient", regexp.MustCompile(`(?i)\b(408|5\d\d|timeout|ECONNRESET|ETIMEDOUT)\b|overloaded|connection reset|timed out`)},
}

func failure(parts ...string) string {
	text := strings.Join(parts, "\n")
	for i, f := range faults {
		if i == 1 && shim.BalanceExhaustedText(text) {
			return "balance"
		}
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
// worker options whose arity and effect are known. --settings is accepted only
// as a path to a readable regular file, never inline JSON; a relative path is
// checked against the worker working directory that will run the worker. Hive
// remote turns pass --settings <file> after -- and that is the one accepted form.
func child(args []string, cwd string) ([]string, string, error) {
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
		case "--mcp-config", "--allowedTools", "--disallowedTools", "--tools", "--permission-mode", "--max-turns", "--json-schema", "--append-system-prompt", "--append-system-prompt-file", "--agents", "--settings", "--output-format", "--session-id", "--resume", "-r":
			if !inline && len(args) > 0 {
				v, args = args[0], args[1:]
			}
			if v != "" && !strings.HasPrefix(v, "-") && (k != "--settings" || readableSettingsFile(v, cwd)) {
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

// readableSettingsFile accepts only a readable regular file at path, refusing
// inline JSON values that would smuggle settings instead of a file. Relative
// paths are resolved from cwd, the worker's directory, without lexical
// cleaning: the router checks the exact path the worker will resolve.
func readableSettingsFile(path, cwd string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return false
	}
	if !filepath.IsAbs(path) {
		path = settingsPath(path, cwd)
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// settingsPath joins a relative settings path to the worker directory without
// cleaning it, so intermediate components like missing/.. resolve the same way
// in the router and in the worker.
func settingsPath(path, cwd string) string {
	cwd = cmp.Or(cwd, ".")
	if strings.HasSuffix(cwd, string(filepath.Separator)) {
		return cwd + path
	}
	return cwd + string(filepath.Separator) + path
}
func prepareJob(j job) (cwd string, args []string, format, task string, budget float64, err error) {
	cwd = cmp.Or(j.cwd, ".")
	if !paths.IsDir(cwd) {
		return "", nil, "", "", 0, fmt.Errorf("invalid working directory")
	}
	args, format, err = child(j.args, cwd)
	if err != nil {
		return "", nil, "", "", 0, err
	}
	task = cmp.Or(os.Getenv("CCMORPH_TASK"), j.id)
	budget, err = strconv.ParseFloat(cmp.Or(j.budget, os.Getenv("CCMORPH_BUDGET_USD"), "0"), 64)
	if err != nil || budget < 0 || math.IsNaN(budget) || math.IsInf(budget, 0) || budget > 0 && !wire.ValidTaskTag(task) {
		return "", nil, "", "", 0, fmt.Errorf("invalid task budget or task tag")
	}
	return cwd, args, format, task, budget, nil
}
func dispatchDeadline(c Config) time.Time {
	var deadline time.Time
	if ts, err := strconv.ParseInt(os.Getenv("CCMORPH_DEADLINE"), 10, 64); err == nil && ts > 0 {
		deadline = time.Unix(ts, 0)
	}
	if c.Timeout > 0 {
		limit := time.Now().Add(time.Duration(c.Timeout * float64(time.Second)))
		if deadline.IsZero() || limit.Before(deadline) {
			deadline = limit
		}
	}
	return deadline
}

func dispatchContext(parent context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(parent, deadline)
}

func dispatchEnv(task, id string, budget float64, stderr io.Writer) ([]string, int) {
	env := append(os.Environ(), WorkerEnv+"=1", "CCMORPH_TASK="+cmp.Or(task, id), fmt.Sprintf("CCMORPH_BUDGET_USD=%g", budget))
	if budget <= 0 {
		return env, 0
	}
	spent, err := quota.TaskSpendUSD(task)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return nil, 1
	}
	if spent >= budget {
		fmt.Fprintln(stderr, "budget_exceeded")
		return nil, 20
	}
	return append(env, fmt.Sprintf("CCMORPH_BUDGET_REMAINING_USD=%g", budget-spent)), 0
}

func parseStreamOutput(raw []byte) (result streamEvent, final []byte, active bool) {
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
	return result, final, active
}

func recordDispatchFailure(ctx context.Context, v *outcome, cmd *exec.Cmd, raw []byte, logText string, result streamEvent, active bool) {
	v.Failure = failure(logText, result.Result, fmt.Sprint(result.Error))
	if ctx.Err() != nil {
		v.Failure = "aborted"
	}
	prelaunch := !active && len(bytes.TrimSpace(raw)) == 0 && (cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == util.RCGatewayDown || prelaunchErr.MatchString(logText))
	if prelaunch {
		v.provider = true
		if v.Failure == "request" {
			v.Failure = "transient"
		}
	}
	v.Preflight = prelaunch || !active && result.Turns != nil && *result.Turns == 0 && result.Usage != nil && v.Usage == (usage{})
}

func shouldRetryDispatch(v outcome, attempt int, fullPin bool) bool {
	return v.Preflight && attempt < 3 && !fullPin &&
		slices.Contains([]string{"quota", "auth", "balance", "model", "effort", "transient"}, v.Failure)
}

type dispatchAttempt struct {
	raw, final, log []byte
	result          streamEvent
	outcome         outcome
	cmd             *exec.Cmd
	err             error
}

func runDispatchAttempt(ctx context.Context, d Decision, id string, attempt int, cwd, prompt string, args, env []string, stderr io.Writer) dispatchAttempt {
	o := d.Pick
	settings := `{"disableAllHooks":true,"env":{"CLAUDE_CODE_PROMPT_CACHE_TTL":"5m","CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL":"5m"}}`
	argv := []string{"run", o.Profile, "--model", o.Model, "--", "--effort", o.Effort, "--strict-mcp-config", "--settings", settings, "--output-format", "stream-json", "--verbose"}
	cmd := exec.CommandContext(ctx, "ccmorph", append(append(argv, args...), "-p")...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second
	var log bytes.Buffer
	cmd.Env, cmd.Dir, cmd.Stdin, cmd.Stderr = env, cwd, strings.NewReader(prompt), &log
	v := d.start(id, attempt)
	raw, runErr := cmd.Output()
	if ctx.Err() != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	result, final, active := parseStreamOutput(raw)
	if result.Usage != nil {
		v.Usage = *result.Usage
	}
	v.End = time.Now().Unix()
	if runErr != nil || result.IsError {
		recordDispatchFailure(ctx, &v, cmd, raw, log.String(), result, active)
	}
	if err := changeState(v.End, v.settle); err != nil {
		fmt.Fprintln(stderr, err)
	}
	return dispatchAttempt{raw: raw, final: final, log: log.Bytes(), result: result, outcome: v, cmd: cmd, err: runErr}
}

func (a dispatchAttempt) emit(out, stderr io.Writer, format string) int {
	stderr.Write(a.log)
	switch {
	case format == "stream-json" || a.final == nil:
		out.Write(a.raw)
	case format == "json":
		out.Write(a.final)
	default:
		fmt.Fprintln(out, a.result.Result)
	}
	switch {
	case a.outcome.Failure == "budget_exceeded":
		return 20
	case a.outcome.Failure == "refused":
		return 21
	case a.err != nil && a.cmd.ProcessState != nil:
		return a.cmd.ProcessState.ExitCode()
	case a.err != nil || a.result.IsError:
		return 1
	default:
		return 0
	}
}

func (rt routerRuntime) dispatch(c Config, j job, out, stderr io.Writer) int {
	cwd, args, format, task, budget, err := prepareJob(j)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	deadline := dispatchDeadline(c)
	id := cmp.Or(j.id, agentproxy.NewPinMarker())
	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer stopSig()
	ctx := sigCtx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = rt.dispatchContext(sigCtx, deadline)
		defer cancel()
	}
	j.req.exclude = make(map[string]bool)
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return 124
		}
		d, err := rt.resolve(ctx, c, &j.req)
		if err != nil {
			if ctx.Err() != nil {
				return 124
			}
			fmt.Fprintln(stderr, err)
			return 3
		}
		if ctx.Err() != nil {
			return 124
		}
		o := d.Pick
		env, code := dispatchEnv(task, id, budget, stderr)
		if code != 0 {
			return code
		}
		if ctx.Err() != nil {
			return 124
		}
		run := runDispatchAttempt(ctx, d, id, attempt, cwd, j.req.prompt, args, env, stderr)
		if ctx.Err() != nil {
			return 124
		}
		if shouldRetryDispatch(run.outcome, attempt, j.req.mode.fullPin) {
			j.req.exclude[o.key()] = true
			j.req.maxTier = cmp.Or(o.Label.Tier, j.req.tier, "top")
			if level(j.req.tier) > level(j.req.maxTier) {
				j.req.tier = j.req.maxTier
				j.req.effort = ""
			}
			continue
		}
		return run.emit(out, stderr, format)
	}
}
