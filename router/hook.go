package router

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akleizor/ccmorph/agentproxy"
	"github.com/akleizor/ccmorph/ordjson"
	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/paths"
)

// The Claude Code hooks. Each reads one event on stdin and never fails the
// tool call: a router error leaves the Agent call as the agent wrote it.

func hookOut(w io.Writer, v any) { _ = json.NewEncoder(w).Encode(v) }

// portableAgent reports whether agent can run on any profile. Built-in Claude
// Code agents (no definition file), plugin agents (plugin:name), project agents
// (<cwd>/.claude/agents/) and shared harness agents (~/.claude/agents/, whose
// store util.SetupProfile symlinks into every provisioned profile) are all
// visible outside this session's home, so every profile runs them. Only a
// definition held solely inside this session's profile home is profile-local.
// The two stores are compared as files, never as path strings: the profile's
// agents dir is a symlink, and a home can be spelled with a trailing slash or
// through a link.
func validAgentName(agent string) bool {
	return agent != "" && !strings.Contains(agent, ":") && !strings.ContainsAny(agent, "/\\") && agent != "." && agent != ".."
}

func portableAgent(agent string) bool {
	if !validAgentName(agent) {
		return true // no name, a plugin namespace, or not a name a definition file could answer
	}
	home := os.Getenv("CLAUDE_CONFIG_DIR")
	if home == "" {
		return true // no separate profile home: ~/.claude/agents is the shared store itself
	}
	localInfo, err := os.Stat(filepath.Join(home, "agents", agent+".md"))
	if err != nil || localInfo.IsDir() {
		return true // no profile-local definition: a built-in, or a project agent
	}
	sharedInfo, err := os.Stat(filepath.Join(paths.ClaudeHome(), "agents", agent+".md"))
	if err == nil && os.SameFile(localInfo, sharedInfo) {
		return true // the shared store's own file: every profile's link reaches it
	}
	return false // defined only inside this session's profile home
}

// agentPinnedModel returns the explicit model pinned in agent's Markdown
// frontmatter, following Claude Code's override order (project .claude/agents,
// session CLAUDE_CONFIG_DIR/agents, shared ~/.claude/agents). The first
// existing definition file wins; an absent model or "inherit" is not pinned.
func agentPinnedModel(agent string) string {
	if !validAgentName(agent) {
		return ""
	}
	var dirs []string
	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		dirs = append(dirs, filepath.Join(cwd, ".claude", "agents"))
	}
	if home := os.Getenv("CLAUDE_CONFIG_DIR"); home != "" {
		dirs = append(dirs, filepath.Join(home, "agents"))
	}
	dirs = append(dirs, filepath.Join(paths.ClaudeHome(), "agents"))
	for _, dir := range dirs {
		p := filepath.Join(dir, agent+".md")
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return ""
		}
		return frontmatterModel(string(b))
	}
	return ""
}

func frontmatterModel(doc string) string {
	lines := strings.Split(doc, "\n")
	if len(lines) < 2 || strings.TrimRight(lines[0], "\r") != "---" {
		return ""
	}
	for _, raw := range lines[1:] {
		line := strings.TrimRight(raw, "\r")
		if line == "---" {
			return ""
		}
		val, ok := strings.CutPrefix(line, "model:")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
			if end := strings.IndexByte(val[1:], val[0]); end >= 0 {
				val = strings.TrimSpace(val[1 : 1+end])
			}
		} else if i := strings.IndexByte(val, '#'); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		if val == "" || strings.EqualFold(val, "inherit") {
			return ""
		}
		return val
	}
	return ""
}

// aliasFor is the Agent tool's model alias that runs model natively in this
// session. A tier the session's env does not pin runs as the profile's own tier
// default, which is what a Remote Control edge serves when it passes the
// aliases through as real Claude ids.
func aliasFor(profile, model string) string {
	want := modelid.TrimWindowMarker(model)
	var conf map[string]string
	confRead := false
	for _, a := range modelid.TierWords {
		v := os.Getenv(modelid.TierEnvKey(a))
		if v == "" {
			if !confRead {
				confRead = true
				var err error
				conf, err = readProfileConf(profile)
				if err != nil {
					noteTierRefusal(profile, err)
				}
			}
			v = conf["env."+modelid.TierEnvKey(a)]
		}
		if v != "" && modelid.TrimWindowMarker(v) == want || v == "" && want == a {
			return a
		}
	}
	return ""
}

// hookStderr is where the hook says what the event's answer must not carry:
// stdout belongs to the PreToolUse contract's JSON, so a conf the hook cannot
// read is named here — for `ccmorph router hook pre` that is the process's
// stderr, where a hook's diagnostics belong (GH-1138). A variable so a test
// can read it.
var hookStderr io.Writer = os.Stderr

// tierRefusalSeen remembers the profiles this process has already named a tier
// refusal for: aliasFor reads a profile's tiers up to three times per route,
// and a notice on each reading is noise — every refused profile is named once
// per process (GH-1138).
var (
	tierRefusalMu   sync.Mutex
	tierRefusalSeen = map[string]bool{}
)

// noteTierRefusal says the skip line every reader shares — the one util spells
// — for a profile whose conf the tier read could not, once per profile per
// process (GH-1138).
func noteTierRefusal(name string, err error) {
	tierRefusalMu.Lock()
	defer tierRefusalMu.Unlock()
	if tierRefusalSeen[name] {
		return
	}
	tierRefusalSeen[name] = true
	fmt.Fprintln(hookStderr, profileRefusalNotice(name, err))
}

func profileTier(name, tier string) string {
	f, err := readProfileConf(name)
	if err != nil {
		noteTierRefusal(name, err)
		return ""
	}
	return f["env."+modelid.TierEnvKey(tier)]
}

// hookBudget is PreToolUse's deadline for the route and its ledger write, under
// the 20 s hooks.json timeout. A variable so a test can shorten it.
var hookBudget = 16 * time.Second

// PreToolUse routes an Agent call: an explicit `@ccmorph` directive on the
// first line of the prompt pins (profile, model, effort) strictly and never
// falls back silently; otherwise a pick the session runs natively gets its
// alias and effort filled in, and unpinned auto-routing never denies a call.
func PreToolUse(in io.Reader, w io.Writer) {
	var ev struct {
		SessionID      string         `json:"session_id"`
		ToolName       string         `json:"tool_name"`
		ToolInput      map[string]any `json:"tool_input"`
		ToolUseID      string         `json:"tool_use_id"`
		TranscriptPath string         `json:"transcript_path"`
	}
	if json.NewDecoder(in).Decode(&ev) != nil || ev.ToolName != "Agent" && ev.ToolName != "Task" {
		return
	}
	str := func(k string) string { return inputString(ev.ToolInput, k) }
	prompt := str("prompt")
	effort := str("effort")
	var hint agentPin
	if pin, found, err := parseAgentPin(prompt); found {
		if err != nil {
			denyPreToolUse(w, err.Error())
			return
		}
		if !pin.isHint() {
			routeAgentPin(w, ev.SessionID, ev.ToolInput, pin)
			return
		}
		if pin.positionalDomain && knownRouterProfile(pin.Domain) {
			if pin.Tier != "" {
				denyPreToolUse(w, fmt.Sprintf("ccmorph: @ccmorph %s/%s matches both profile %q and router domain %q; write profile=%s model=%s or domain=%s tier=%s",
					pin.Domain, pin.Tier, pin.Domain, pin.Domain, pin.Domain, pin.Tier, pin.Domain, pin.Tier))
			} else {
				denyPreToolUse(w, fmt.Sprintf("ccmorph: @ccmorph %q matches both a profile and a router domain; write profile=%s or domain=%s",
					pin.Domain, pin.Domain, pin.Domain))
			}
			return
		}
		hint = pin
		prompt = pin.Prompt
		if pin.Effort != "" {
			effort = pin.Effort
		}
	}
	emitted := false
	defer func() {
		if !emitted && hint.isHint() {
			hookOut(w, map[string]any{"hookSpecificOutput": map[string]any{
				"hookEventName": "PreToolUse",
				"updatedInput":  cloneToolInput(ev.ToolInput, prompt, effort),
			}})
		}
	}()
	if os.Getenv(WorkerEnv) == "1" { // a worker's own subagents run as it asked
		return
	}
	c, err := LoadConfig()
	if err != nil || !c.Enabled {
		return
	}
	unrouted := func(reason string, extra ...Row) {
		row := Row{"ts": nowSec(), "event": "unrouted", "reason": reason, "tool_use_id": ev.ToolUseID}
		for _, e := range extra {
			for k, v := range e {
				if v != "" {
					row[k] = v
				}
			}
		}
		if err := outcomeAppend(row); err != nil {
			reportLedgerError("unrouted outcome for "+ev.ToolUseID, err)
		}
	}
	subagent := str("subagent_type")
	inputModel := str("model")
	if inputModel != "" && !strings.EqualFold(inputModel, "inherit") {
		unrouted("pinned", Row{"pin_source": "input", "model": inputModel, "subagent_type": subagent})
		return
	}
	if subagent == "fork" {
		unrouted("pinned", Row{"pin_source": "fork", "subagent_type": subagent})
		return
	}
	if fm := agentPinnedModel(subagent); fm != "" {
		unrouted("pinned", Row{"pin_source": "agent", "model": fm, "subagent_type": subagent})
		return
	}
	session := sessionProfile(ev.SessionID)
	var only []string
	if !portableAgent(str("subagent_type")) {
		only = []string{session}
	}
	// One window for both routes: hookBudget is an absolute deadline under the
	// hooks.json timeout, and Decide hands its deadline to every ledger write
	// that follows, so the second route shares the window the hook started
	// with instead of re-arming it (#873).
	deadline := time.Now().Add(hookBudget)
	homeModel := sessionModel(ev.TranscriptPath)
	deliver := func(d Decision, alias, via string, extra Row, allowRetry bool, stage func() error) (delivered, retry bool) {
		startedAt := nowSec()
		claimed := claimProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt)
		if !claimed && allowRetry {
			return false, true
		}
		if stage != nil {
			if err := stage(); err != nil {
				if claimed {
					releaseProbeLeases(d.Pick.Profile, d.Pick.RouterProfile(), d.Pick.Model, startedAt)
				}
				return false, false
			}
		}
		extra["ts"] = startedAt
		emitted = true
		reserve(newID("native"), d, prompt, extra)
		input := cloneToolInput(ev.ToolInput, prompt, d.Pick.Effort)
		if alias != "" {
			input["model"] = alias
		} else if strings.EqualFold(inputModel, "inherit") {
			delete(input, "model")
		}
		hookOut(w, map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "updatedInput": input,
			"additionalContext": fmt.Sprintf("router: %s → %s · %s · effort %s%s.", d.Task.Label(), d.Pick.RouterProfile(), d.Pick.Model, d.Pick.Effort, via)}})
		return true, false
	}
	reqDomain, reqTier, taskSource := hint.Domain, hint.Tier, ""
	for attempt := range 2 {
		allowRetry := attempt == 0 && time.Now().Before(deadline)
		d, err := Decide(c, Request{Prompt: prompt, Domain: reqDomain, Tier: reqTier, Effort: effort, Only: only, Home: session,
			HomeModel: homeModel, Deadline: deadline})
		if err != nil || d.Pick == nil { // the router picks a model; it never blocks the call
			reason := "no profile serves this agent's domain and tier"
			if err != nil {
				reason = err.Error()
			}
			unrouted(reason)
			return
		}
		if taskSource == "" {
			reqDomain, reqTier, taskSource = d.Task.Domain, d.Task.Tier, d.Task.Source
		} else {
			d.Task.Source = taskSource
		}
		alias := ""
		if d.Pick.Profile == session {
			alias = aliasFor(session, d.Pick.Model)
		}
		// An edge session's proxy serves any profile it holds: the pick runs as this
		// session's own subagent, its requests sent to the picked profile. The Agent
		// tool takes only Claude's aliases, so the model is left to the proxy.
		if alias == "" {
			if word, ok := edgeWord(d.Pick.Profile, deadline); ok {
				if done, retry := deliver(d, "", " (through the edge)", Row{"tool_use_id": ev.ToolUseID, "native": true, "edge": word}, allowRetry,
					func() error { return leavePick(ev.SessionID, prompt, word, d.Pick.Model) }); done {
					return
				} else if retry {
					continue
				}
			}
			// Any other ccmorph session runs behind the launcher's agent proxy,
			// which serves the profiles whose sign-in it can carry.
			if dir := os.Getenv(agentproxy.DirEnv); dir != "" && proxyServes(d.Pick.Profile) {
				if done, retry := deliver(d, "", " (through the agent proxy)", Row{"tool_use_id": ev.ToolUseID, "native": true, "proxy": d.Pick.Profile}, allowRetry,
					func() error {
						return agentproxy.LeavePick(dir, ev.SessionID, prompt, agentproxy.Pick{Word: d.Pick.Profile, Model: d.Pick.Model})
					}); done {
					return
				} else if retry {
					continue
				}
			}
		}
		if alias == "" && session != "" { // pick the best model this session runs natively from the scored pool
			var native []Option
			for _, o := range d.ranked {
				if o.Profile == session && aliasFor(session, o.Model) != "" {
					native = append(native, o)
				}
			}
			if len(native) > 0 {
				ranked := Choose(native, c.Order)
				d.ranked = ranked
				d.Pick = &ranked[0]
				d.Shortlist = ranked[:min(8, len(ranked))]
				alias = aliasFor(session, d.Pick.Model)
			}
		}
		if alias == "" { // never deny the call to force a delegate
			unrouted("pick is on profile " + d.Pick.RouterProfile())
			return
		}
		if done, retry := deliver(d, alias, "", Row{"tool_use_id": ev.ToolUseID, "native": true}, allowRetry, nil); done {
			return
		} else if retry {
			continue
		}
		return
	}
}

func resultText(v any) string {
	if blocks, ok := v.([]any); ok {
		var parts []string
		for _, b := range blocks {
			if m, ok := b.(map[string]any); ok {
				s, _ := m["text"].(string)
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	}
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// hookFailureText joins a hook's answer text with any non-empty structured
// error fields so both classifyFailure and completeWithUsage see the full
// failure payload (including ev.Error on PostToolUse and SubagentStop).
func hookFailureText(text string, errs ...any) string {
	var parts []string
	if strings.TrimSpace(text) != "" {
		parts = append(parts, text)
	}
	for _, e := range errs {
		if s := strings.TrimSpace(resultText(e)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "\n")
}

// PostToolUse joins an Agent result to its route; an async launch stores its agent id.
func PostToolUse(in io.Reader, w io.Writer) {
	var ev struct {
		ToolName     string `json:"tool_name"`
		ToolUseID    string `json:"tool_use_id"`
		ToolResponse any    `json:"tool_response"`
		Error        any    `json:"error"`
	}
	if json.NewDecoder(in).Decode(&ev) != nil || ev.ToolName != "Agent" && ev.ToolName != "Task" {
		return
	}
	resp, ok := ev.ToolResponse.(map[string]any)
	if !ok {
		resp = map[string]any{"content": ev.ToolResponse}
	}
	if resp["status"] == "async_launched" {
		if _, err := ledgerUpdate(ev.ToolUseID, Row{"agent_id": resp["agentId"]}); err != nil {
			reportLedgerError(ev.ToolUseID, err)
		}
		return
	}
	c, err := LoadConfig()
	if err != nil {
		return
	}
	text, status := resultText(resp["content"]), fmt.Sprint(resp["status"])
	failed := ordjson.Truthy(resp["is_error"]) || ordjson.Truthy(resp["error"]) || ordjson.Truthy(ev.Error) || status == "failed" || status == "error"
	errText := text
	if failed {
		errText = hookFailureText(text, resp["error"], ev.Error)
	}
	hard := classifyHookFailure(c, errText, failed, status)
	if hint := completeWithUsage(c, ev.ToolUseID, errText, hard, responseUsage(resp)); hint != "" {
		hookOut(w, map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PostToolUse", "additionalContext": hint}})
	}
}

// PostToolUseFailure settles a failed Agent/Task tool call when Claude Code
// fires PostToolUseFailure instead of PostToolUse, so router health backoff,
// capability mismatches, and probe leases update on tool errors. User
// interrupts (is_interrupt) settle as aborted without penalising the model.
func PostToolUseFailure(in io.Reader, w io.Writer) {
	var ev struct {
		ToolName    string `json:"tool_name"`
		ToolUseID   string `json:"tool_use_id"`
		Error       any    `json:"error"`
		IsInterrupt bool   `json:"is_interrupt"`
	}
	if json.NewDecoder(in).Decode(&ev) != nil || ev.ToolName != "Agent" && ev.ToolName != "Task" {
		return
	}
	c, err := LoadConfig()
	if err != nil {
		return
	}
	var errText, hard string
	if ev.IsInterrupt {
		hard = "aborted"
	} else {
		errText = strings.TrimSpace(resultText(ev.Error))
		hard = classifyFailure(c, errText, true, "failed")
	}
	if hint := complete(c, ev.ToolUseID, errText, hard); hint != "" {
		hookOut(w, map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PostToolUseFailure", "additionalContext": hint}})
	}
}

// classifyHookFailure skips the empty-text failure verdict when the hook
// reports a non-error completion with no trailing assistant text (matching
// classifyWorkerFailure's blank-answer success guard).
func classifyHookFailure(c Config, text string, failed bool, status string) string {
	if !failed && strings.TrimSpace(text) == "" && (status == "" || status == "<nil>" || status == "completed") {
		return ""
	}
	return classifyFailure(c, text, failed, status)
}

// SubagentStop joins a background agent's final answer to its route.
func SubagentStop(in io.Reader, w io.Writer) {
	var ev struct {
		AgentType      string `json:"agent_type"`
		AgentID        string `json:"agent_id"`
		ToolUseID      string `json:"tool_use_id"`
		LastMessage    any    `json:"last_assistant_message"`
		TranscriptPath string `json:"agent_transcript_path"`
		Error          any    `json:"error"`
		Status         string `json:"status"`
	}
	if json.NewDecoder(in).Decode(&ev) != nil || ev.AgentType == "" {
		return
	}
	text := resultText(ev.LastMessage)
	if text == "" && ev.TranscriptPath != "" {
		text = lastAssistant(ev.TranscriptPath)
	}
	c, err := LoadConfig()
	if err != nil {
		return
	}
	id := ev.AgentID
	if id == "" {
		id = ev.ToolUseID
	}
	failed := ordjson.Truthy(ev.Error) || ev.Status == "failed" || ev.Status == "error"
	errText := text
	if failed {
		errText = hookFailureText(text, ev.Error)
	}
	hard := classifyHookFailure(c, errText, failed, ev.Status)
	// The agent's binding stays: Claude Code can resume a stopped agent under
	// the same id, and its transcript holds the pick's reasoning blocks, which
	// only the pick's endpoint accepts. The run dir goes with the run, and the
	// edge sweeps an old binding.
	if hint := completeWithUsage(c, id, errText, hard, transcriptUsage(ev.TranscriptPath)); hint != "" {
		hookOut(w, map[string]any{"systemMessage": hint})
	}
}

// sessionModel is the model the session's last assistant turn ran: the hook is
// handed the path, and that model is the only one whose prompt cache is warm
// for a spawn. util.TranscriptModel owns the scan and the owner rule's edges;
// "" when it cannot be read, and the caller then falls back to the profile's
// aliases.
func sessionModel(path string) string { return util.TranscriptModel(path) }

func lastAssistant(path string) string {
	b, ok := util.ReadTranscriptTail(path)
	if !ok {
		return ""
	}
	for _, line := range slices.Backward(bytes.Split(b, []byte{'\n'})) {
		var e struct {
			Message struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) == nil && e.Message.Role == "assistant" {
			if t := resultText(e.Message.Content); t != "" {
				return t
			}
		}
	}
	return ""
}

// responseUsage reads token counts from a PostToolUse Agent tool_response map
// when Claude Code includes a usage summary object.
func responseUsage(resp map[string]any) turnUsage {
	u, ok := resp["usage"].(map[string]any)
	if !ok {
		return turnUsage{}
	}
	get := func(k string) int64 {
		if f, ok := u[k].(float64); ok && f > 0 {
			return int64(f)
		}
		return 0
	}
	return turnUsage{
		In:         get("input_tokens"),
		CacheRead:  get("cache_read_input_tokens"),
		CacheWrite: get("cache_creation_input_tokens"),
		Out:        get("output_tokens"),
	}
}

// transcriptUsage sums token usage across assistant turns in a subagent
// transcript JSONL, deduplicating streaming block records by message.id so each
// API turn is counted once (using its final reported usage).
func transcriptUsage(path string) turnUsage {
	if path == "" {
		return turnUsage{}
	}
	f, ok := util.OpenTranscript(path)
	if !ok {
		return turnUsage{}
	}
	defer f.Close()
	byID := map[string]turnUsage{}
	var anon turnUsage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	usageNeedle := []byte(`"usage"`)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, usageNeedle) {
			continue
		}
		var e struct {
			Message struct {
				ID    string `json:"id"`
				Role  string `json:"role"`
				Usage *struct {
					In         int64 `json:"input_tokens"`
					CacheRead  int64 `json:"cache_read_input_tokens"`
					CacheWrite int64 `json:"cache_creation_input_tokens"`
					Out        int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Message.Role != "assistant" || e.Message.Usage == nil {
			continue
		}
		u := turnUsage{
			In:         max(0, e.Message.Usage.In),
			CacheRead:  max(0, e.Message.Usage.CacheRead),
			CacheWrite: max(0, e.Message.Usage.CacheWrite),
			Out:        max(0, e.Message.Usage.Out),
		}
		if u.total() == 0 {
			continue
		}
		if e.Message.ID != "" {
			byID[e.Message.ID] = u
		} else {
			anon.add(u)
		}
	}
	total := anon
	for _, u := range byID {
		total.add(u)
	}
	return total
}

var sinceRe = regexp.MustCompile(`^(\d+(?:\.\d+)?)([hmd])$`)
