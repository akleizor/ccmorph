package router

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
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

// Project and shared definitions are portable. A definition private to the
// active profile must run there; profile symlinks to the shared store are OK.
func validAgentName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `:/\`)
}

func portableAgent(agent string) bool {
	home := os.Getenv("CLAUDE_CONFIG_DIR")
	if home == "" || !validAgentName(agent) {
		return true
	}
	path := filepath.Join("agents", agent+".md")
	local, err := os.Stat(filepath.Join(home, path))
	if err != nil || local.IsDir() {
		return true
	}
	shared, err := os.Stat(filepath.Join(paths.ClaudeHome(), path))
	return err == nil && os.SameFile(local, shared)
}

func agentPinnedModel(agent string) string {
	if !validAgentName(agent) {
		return ""
	}
	for _, home := range []string{".claude", os.Getenv("CLAUDE_CONFIG_DIR"), paths.ClaudeHome()} {
		if home == "" {
			continue
		}
		p := filepath.Join(home, "agents", agent+".md")
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			doc, _ := os.ReadFile(p)
			return frontmatterModel(string(doc))
		}
	}
	return ""
}

func frontmatterModel(doc string) string {
	start, body, ok := strings.Cut(doc, "\n")
	if !ok || strings.TrimRight(start, "\r") != "---" {
		return ""
	}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.TrimRight(line, "\r") == "---" {
			break
		}
		v, ok := strings.CutPrefix(line, "model:")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) > 1 && (v[0] == '"' || v[0] == '\'') {
			if quoted, _, ok := strings.Cut(v[1:], v[:1]); ok {
				v = quoted
			}
		} else {
			v, _, _ = strings.Cut(v, "#")
		}
		if v = strings.TrimSpace(v); !strings.EqualFold(v, "inherit") {
			return v
		}
		break
	}
	return ""
}

func aliasFor(profile, model string) string {
	want := modelid.TrimWindowMarker(model)
	for _, a := range modelid.TierWords {
		v := os.Getenv(modelid.TierEnvKey(a))
		if v == "" {
			v = profileTier(profile, a)
		}
		if v != "" && modelid.TrimWindowMarker(v) == want || want == a && (v == "" || strings.HasPrefix(modelid.TierWord(v), "claude-"+a+"-")) {
			return a
		}
	}
	return ""
}

// Hook stdout is reserved for the host's JSON response.
var hookStderr io.Writer = os.Stderr

var (
	tierRefusalMu   sync.Mutex
	tierRefusalSeen = map[string]bool{}
)

// Report unreadable profiles once, not once per alias.
func profileTier(name, tier string) string {
	f, err := readProfileConf(name)
	if err != nil {
		tierRefusalMu.Lock()
		defer tierRefusalMu.Unlock()
		if !tierRefusalSeen[name] {
			tierRefusalSeen[name] = true
			fmt.Fprintln(hookStderr, profileRefusalNotice(name, err))
		}
		return ""
	}
	return f["env."+modelid.TierEnvKey(tier)]
}

// One deadline covers classification, edge handoff and the ledger write.
var hookBudget = 16 * time.Second

// PreToolUse routes an Agent call: an explicit `@ccmorph` directive on the
// first line of the prompt pins (profile, model, effort) strictly and never
// falls back silently; otherwise a pick the session runs natively gets its
// alias and effort filled in. A failed decision never inherits a default.
func PreToolUse(in io.Reader, w io.Writer) {
	var ev struct {
		SessionID      string         `json:"session_id"`
		ToolName       string         `json:"tool_name"`
		ToolInput      map[string]any `json:"tool_input"`
		ToolUseID      string         `json:"tool_use_id"`
		TranscriptPath string         `json:"transcript_path"`
	}
	if json.NewDecoder(in).Decode(&ev) != nil {
		if Enabled() {
			denyPreToolUse(w, "ccmorph: invalid Agent hook input")
		}
		return
	}
	if ev.ToolName != "Agent" && ev.ToolName != "Task" {
		return
	}
	str := func(k string) string { return inputString(ev.ToolInput, k) }
	hint, found, err := parseAgentPin(str("prompt"))
	switch {
	case err != nil:
		denyPreToolUse(w, err.Error())
		return
	case found && !hint.isHint():
		routeAgentPin(w, ev.SessionID, ev.ToolInput, hint)
		return
	case hint.positionalDomain && knownRouterProfile(hint.Domain):
		name := hint.Domain
		if hint.Tier == "" {
			denyPreToolUse(w, fmt.Sprintf("ccmorph: @ccmorph %q matches both a profile and a router domain; write profile=%s or domain=%s", name, name, name))
		} else {
			denyPreToolUse(w, fmt.Sprintf("ccmorph: @ccmorph %[1]s/%[2]s matches both profile %[1]q and router domain %[1]q; write profile=%[1]s model=%[2]s or domain=%[1]s tier=%[2]s", name, hint.Tier))
		}
		return
	}
	prompt, effort := cmp.Or(hint.Prompt, str("prompt")), cmp.Or(hint.Effort, str("effort"))
	pass := func() {
		if found {
			updateAgent(w, ev.ToolInput, prompt, effort, str("model"), "")
		}
	}
	c, err := LoadConfig()
	if err != nil {
		denyPreToolUse(w, "ccmorph: cannot read router.json: "+err.Error())
		return
	}
	if !c.Enabled {
		pass()
		return
	}
	unrouted := func(reason string, fields Row) {
		row := Row{"ts": nowSec(), "event": "unrouted", "reason": reason, "tool_use_id": ev.ToolUseID}
		maps.Copy(row, fields)
		if err := outcomeAppend(row); err != nil {
			reportLedgerError("unrouted outcome for "+ev.ToolUseID, err)
		}
	}
	deny := func(reason string) {
		unrouted(reason, nil)
		denyPreToolUse(w, "ccmorph: "+reason+"; check ccmorph router status or pin @ccmorph <profile>/<model>")
	}
	session, agent := sessionProfile(ev.SessionID), str("subagent_type")
	model, source := strings.TrimSpace(str("model")), "input"
	if model == "" || strings.EqualFold(model, "inherit") {
		if agent == "fork" {
			model, source = sessionModel(ev.TranscriptPath), "fork"
		} else {
			model, source = agentPinnedModel(agent), "agent"
		}
	}
	if model != "" || source == "fork" {
		if !permittedTarget(c, session, model, true, Task{}) {
			deny("agent profile or model is disabled, advisor-only or unresolved")
			return
		}
		fields := Row{"pin_source": source}
		if agent != "" {
			fields["subagent_type"] = agent
		}
		if model != "" {
			fields["model"] = model
		}
		unrouted("pinned", fields)
		pass()
		return
	}
	if os.Getenv(WorkerEnv) == "1" {
		pass()
		return
	}
	if strings.TrimSpace(prompt) == "" && str("resume") == "" {
		deny("missing Agent prompt")
		return
	}
	req := Request{Prompt: prompt, Domain: hint.Domain, Tier: hint.Tier, Effort: effort, Home: session,
		HomeModel: sessionModel(ev.TranscriptPath), Deadline: time.Now().Add(hookBudget)}
	if !portableAgent(agent) {
		req.Only = []string{session}
	}
	d, err := decideBy(req.Deadline, c, req)
	if err != nil {
		deny(err.Error())
		return
	}
	if d.Pick == nil {
		deny("no profile serves this agent's domain and tier")
		return
	}
	// Consider the winning remote route once, then only already-ranked native
	// candidates. No second classification, fresh quota sweep or default model.
	for i := range d.ranked {
		o := &d.ranked[i]
		local := o.Profile == session
		alias := ""
		if local {
			alias = aliasFor(session, o.Model)
		}
		if i > 0 && alias == "" {
			continue
		}
		if !permittedTarget(c, o.Profile, o.Model, local, d.Task) || alias != "" && !modelRoutable(c, c.Profiles[session], c.Profiles[o.RouterProfile()], alias) {
			continue
		}
		at := nowSec()
		if !claimProbeLeases(o.Profile, o.RouterProfile(), o.Model, at) {
			continue
		}
		extra := Row{"ts": at, "tool_use_id": ev.ToolUseID, "native": true}
		text, via := prompt, ""
		if alias == "" {
			binding, err := bindAgent(o.Profile, req.Deadline, false)
			if err == nil {
				text, err = stagePick(binding.dir, ev.SessionID, prompt, binding.word, o.Model)
			}
			if err != nil {
				releaseProbeLeases(o.Profile, o.RouterProfile(), o.Model, at)
				continue
			}
			extra[binding.key] = binding.word
			via = binding.via()
			// First-party tiers need the concrete ID chosen by Claude Code.
			if modelid.IsTier(o.Model) && os.Getenv(modelid.TierEnvKey(o.Model)) == "" {
				alias = o.Model
			}
		}
		d.Pick = o
		reserve(newID("native"), d, prompt, extra)
		note := fmt.Sprintf("router: %s → %s · %s · effort %s%s.", d.Task.Label(), o.RouterProfile(), o.Model, o.Effort, via)
		updateAgent(w, ev.ToolInput, text, o.Effort, alias, note)
		return
	}
	deny("no eligible route could be delivered")
}

// permittedTarget checks both the requested name and its effective binding.
// Only an explicit profile/model directive may bypass these checks.
func permittedTarget(c Config, name, model string, local bool, task Task) bool {
	base := c.Profiles[name]
	if base.Disabled || base.Reserved {
		return false
	}
	conf, err := readProfileConf(name)
	if err != nil {
		return false
	}
	if model == "" || strings.EqualFold(model, "inherit") {
		model = cmp.Or(conf["env.ANTHROPIC_MODEL"], conf["model"])
		if local {
			model = cmp.Or(os.Getenv("ANTHROPIC_MODEL"), model)
		}
		if model == "" {
			return len(c.DisabledModels)+len(c.AdvisorOnly)+len(base.DisabledModels) == 0
		}
	}
	spec := agentproxy.TargetSpec{Tiers: confEnvTiers(conf), ModelMap: parseConfModelMap(conf)}
	if local {
		for _, a := range modelid.TierWords {
			if v := os.Getenv(modelid.TierEnvKey(a)); v != "" {
				spec.Tiers[a] = v
			}
		}
		if port, ok := edgePort(); ok {
			switch name {
			case filepath.Base(os.Getenv("CLAUDE_CONFIG_DIR")):
				spec = edgeTargetSpec("account", port, conf, spec)
			case agentproxy.EdgeRoute(rcBridge(), port):
				spec = edgeTargetSpec("route", port, conf, spec)
			}
		}
	}
	tier := modelid.TierWord(model)
	target := cmp.Or(spec.ModelMap[model], spec.ModelMap[tier], spec.Tiers[tier], model)
	pool := c.Profiles[resolvePoolForModelFrom(loadPoolRegistry(), name, target)]
	if pool.Disabled || pool.Reserved {
		return false
	}
	for _, id := range []string{model, target} {
		l, _ := configLabel(c.Labels, id)
		if !modelRoutable(c, base, pool, id) || aboveTier(task, id, l.Tier) {
			return false
		}
	}
	return true
}

func resultText(v any) string {
	if v == nil {
		return ""
	}
	blocks, ok := v.([]any)
	if !ok {
		return fmt.Sprint(v)
	}
	var parts []string
	for _, b := range blocks {
		if m, ok := b.(map[string]any); ok {
			parts = append(parts, inputString(m, "text"))
		}
	}
	return strings.Join(parts, "\n")
}

func PostToolUse(in io.Reader, w io.Writer)        { settleHook(in, w, "PostToolUse") }
func PostToolUseFailure(in io.Reader, w io.Writer) { settleHook(in, w, "PostToolUseFailure") }
func SubagentStop(in io.Reader, w io.Writer)       { settleHook(in, w, "SubagentStop") }

// Translate each host event into one outcome. An asynchronous launch only
// attaches the agent ID: its later stop carries the answer and token totals.
func settleHook(in io.Reader, w io.Writer, event string) {
	var ev struct {
		ToolName       string `json:"tool_name"`
		ToolUseID      string `json:"tool_use_id"`
		ToolResponse   any    `json:"tool_response"`
		Error          any    `json:"error"`
		IsInterrupt    bool   `json:"is_interrupt"`
		AgentType      string `json:"agent_type"`
		AgentID        string `json:"agent_id"`
		LastMessage    any    `json:"last_assistant_message"`
		TranscriptPath string `json:"agent_transcript_path"`
		Status         string `json:"status"`
	}
	if json.NewDecoder(in).Decode(&ev) != nil {
		return
	}
	stop := event == "SubagentStop"
	if stop && ev.AgentType == "" || !stop && ev.ToolName != "Agent" && ev.ToolName != "Task" {
		return
	}
	id, status := ev.ToolUseID, ev.Status
	var usage turnUsage
	var text, hard string
	var responseErr any
	failed := ordjson.Truthy(ev.Error)
	switch event {
	case "PostToolUse":
		resp, ok := ev.ToolResponse.(map[string]any)
		if !ok {
			resp = map[string]any{"content": ev.ToolResponse}
		}
		if resp["status"] == "async_launched" {
			if _, err := ledgerUpdate(id, Row{"agent_id": resp["agentId"]}); err != nil {
				reportLedgerError(id, err)
			}
			return
		}
		text, status, usage = resultText(resp["content"]), fmt.Sprint(resp["status"]), responseUsage(resp)
		responseErr = resp["error"]
		failed = failed || ordjson.Truthy(resp["is_error"]) || ordjson.Truthy(responseErr)
	case "PostToolUseFailure":
		if ev.IsInterrupt {
			hard = "aborted"
		} else {
			status = "failed"
		}
	case "SubagentStop":
		id = cmp.Or(ev.AgentID, id)
		text = resultText(ev.LastMessage)
		if text == "" && ev.TranscriptPath != "" {
			text = lastAssistant(ev.TranscriptPath)
		}
		usage = transcriptUsage(ev.TranscriptPath)
	}
	c, err := LoadConfig()
	if err != nil {
		return
	}
	if hard == "" {
		failed = failed || status == "failed" || status == "error"
		if failed {
			parts := []string{text, strings.TrimSpace(resultText(responseErr)), strings.TrimSpace(resultText(ev.Error))}
			text = strings.Join(slices.DeleteFunc(parts, func(s string) bool { return strings.TrimSpace(s) == "" }), "\n")
		}
		// A successful empty hook event is not evidence of a model outage.
		if failed || strings.TrimSpace(text) != "" || status != "" && status != "<nil>" && status != "completed" {
			hard = classifyFailure(c, text, failed, status)
		}
	}
	hint := completeWithUsage(c, id, text, hard, usage)
	if hint == "" {
		return
	}
	if stop {
		hookOut(w, Row{"systemMessage": hint})
	} else {
		hookOut(w, Row{"hookSpecificOutput": Row{"hookEventName": event, "additionalContext": hint}})
	}
}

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
	usage, _ := resp["usage"].(map[string]any)
	count := func(k string) int64 { v, _ := usage[k].(float64); return max(0, int64(v)) }
	return turnUsage{In: count("input_tokens"), CacheRead: count("cache_read_input_tokens"), CacheWrite: count("cache_creation_input_tokens"), Out: count("output_tokens")}
}

// Streaming blocks repeat totals for the same message ID, so only the last
// reading counts. Anonymous messages cannot be deduplicated.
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
				ID    string     `json:"id"`
				Role  string     `json:"role"`
				Usage *turnUsage `json:"usage"`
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
