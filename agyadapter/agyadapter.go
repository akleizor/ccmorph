// Package agyadapter serves the Anthropic Messages API from the Antigravity
// `agy` CLI, so a ccmorph profile can route Claude Code, the router and Remote
// Control at agy with full tool calling, effort, token counting, streaming,
// error mapping, and model-catalogue caching.
//
// One HTTP request is one agy turn: the request's system prompt, tool
// declarations and messages become the turn's prompt, which rides stdin as one
// stream-json record rather than argv, and agy's answer becomes an Anthropic
// message (including tool_use blocks when the caller supplied tools). A
// streaming client reads agy's own deltas as they are written; its terminal
// result closes the stream with the turn's usage.
package agyadapter

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
	"github.com/akleizor/ccmorph/util/modelid"
	"github.com/akleizor/ccmorph/util/proc"
)

// Model is one row of `agy models` in the listing's own shape: the id a
// request names, its display name, and the endpoint this adapter serves.
type Model struct {
	ID                 string   `json:"id"`
	Object             string   `json:"object"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportedEndpoints []string `json:"supported_endpoints"`
}

// Result is the terminal result event of one agy `--output-format stream-json`
// turn.
type Result struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error,omitempty"`
	Usage          struct {
		InputTokens     int `json:"input_tokens"`
		OutputTokens    int `json:"output_tokens"`
		CacheReadTokens int `json:"cache_read_tokens"`
		ThinkingTokens  int `json:"thinking_tokens"`
	} `json:"usage"`
}

// Server answers Anthropic requests from agy turns. Agy is the CLI to run,
// Key (when set) must match the caller's x-api-key or bearer token, and
// WorkDir (when set) isolates agy's working directory from the bridge daemon.
type Server struct {
	Agy       string
	Key       string
	WorkDir   string
	ModelsTTL time.Duration

	mu             sync.Mutex
	cachedModels   []Model
	modelsAt       time.Time
	modelsInflight chan struct{}

	tagOnce sync.Once
	tag     string
}

func (s *Server) toolTag() string {
	s.tagOnce.Do(func() { s.tag = newToolTag() })
	return s.tag
}

// turnTimeout bounds one turn: an agentic turn may take several minutes, and
// no caller waits forever.
const (
	turnTimeout      = 15 * time.Minute
	defaultModelsTTL = 5 * time.Minute
	maxRequestBytes  = 32 << 20 // 32 MiB: covers long Claude Code sessions with 100+ tool schemas
)

// Handler routes the Anthropic endpoints Claude Code and ccmorph's readers use.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/models", s.models)
	mux.HandleFunc("/v1/messages", s.messages)
	mux.HandleFunc("/v1/messages/count_tokens", s.countTokens)
	return mux
}

// authorized is whether the caller may use this endpoint: an empty Key keeps
// the endpoint open (a loopback test server), a set Key is required on every
// request as either header Anthropic clients send.
func (s *Server) authorized(r *http.Request) bool {
	if s.Key == "" {
		return true
	}
	if r.Header.Get("x-api-key") == s.Key {
		return true
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == s.Key
}

func (s *Server) modelsTTL() time.Duration {
	if s.ModelsTTL > 0 {
		return s.ModelsTTL
	}
	return defaultModelsTTL
}

// PrewarmModels populates the in-memory /v1/models cache in the background so
// short-timeout callers (such as `ccmorph probe` or launch checks) get an
// immediate reply instead of waiting on a cold `agy models` startup.
func (s *Server) PrewarmModels(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, _ = s.loadModels(pctx)
}

// loadModels returns the cached catalogue while fresh, coalescing concurrent
// cold refreshes into one `agy models` invocation.
func (s *Server) loadModels(ctx context.Context) ([]Model, error) {
	for {
		s.mu.Lock()
		if len(s.cachedModels) > 0 && time.Since(s.modelsAt) < s.modelsTTL() {
			rows := append([]Model(nil), s.cachedModels...)
			s.mu.Unlock()
			return rows, nil
		}
		if wait := s.modelsInflight; wait != nil {
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		s.modelsInflight = done
		s.mu.Unlock()

		list, err := util.AgyModels(ctx, s.Agy)
		var rows []Model
		if err == nil {
			rows = make([]Model, 0, len(list))
			for _, m := range list {
				rows = append(rows, Model{
					ID:                 m.ID,
					Object:             "model",
					DisplayName:        m.Name,
					SupportedEndpoints: []string{"/v1/messages"},
				})
			}
		}

		s.mu.Lock()
		if err == nil {
			s.cachedModels = rows
			s.modelsAt = time.Now()
		}
		s.modelsInflight = nil
		close(done)
		s.mu.Unlock()

		if err != nil {
			return nil, err
		}
		return append([]Model(nil), rows...), nil
	}
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	rows, err := s.loadModels(ctx)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "agy models failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows, "has_more": false})
}

type thinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type outputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *outputFormat `json:"format,omitempty"`
}

// messagesRequest is the Anthropic Messages API request surface this adapter
// translates into an agy turn.
type messagesRequest struct {
	Model         string          `json:"model"`
	System        any             `json:"system"`
	Messages      []message       `json:"messages"`
	Tools         []toolDef       `json:"tools,omitempty"`
	ToolChoice    *toolChoice     `json:"tool_choice,omitempty"`
	Thinking      *thinkingConfig `json:"thinking,omitempty"`
	OutputConfig  *outputConfig   `json:"output_config,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	MaxTokens     int             `json:"max_tokens"`
	Stream        bool            `json:"stream"`
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type agyOpts struct {
	model      string
	effort     string
	jsonSchema string
	workDir    string
}

// hasEffortSuffix reports whether an agy model id already bakes an effort tier
// into its name (e.g. model-alpha-low, gemini-4-hydrogen-xhigh). agy
// rejects combining such a model id with --effort of another level.
func hasEffortSuffix(model string) bool {
	low := strings.ToLower(model)
	for _, s := range []string{"-none", "-low", "-medium", "-high", "-xhigh", "-max"} {
		if strings.HasSuffix(low, s) {
			return true
		}
	}
	return false
}

func resolveEffort(model string, req messagesRequest) string {
	if hasEffortSuffix(model) {
		return ""
	}
	if req.OutputConfig != nil {
		switch e := strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort)); e {
		case "none", "low", "medium", "high", "xhigh", "max":
			return e
		}
	}
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		return "none"
	}
	return ""
}

func resolveJSONSchema(req messagesRequest, hasActiveTools bool) string {
	if hasActiveTools || req.OutputConfig == nil || req.OutputConfig.Format == nil {
		return ""
	}
	if req.OutputConfig.Format.Type != "json_schema" || len(req.OutputConfig.Format.Schema) == 0 {
		return ""
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, req.OutputConfig.Format.Schema); err != nil {
		return ""
	}
	return compact.String()
}

func (s *Server) buildMessagesPrompt(req messagesRequest) (prompt, tag string, allowed map[string]bool, hasActiveTools bool, err error) {
	tools, allowed, err := activeTools(req.Tools, req.ToolChoice)
	if err != nil {
		return "", "", nil, false, err
	}
	sys := textOf(req.System)
	if len(tools) > 0 {
		tag = s.toolTag()
		preamble := formatToolInstructions(tag, tools, req.ToolChoice)
		if sys != "" {
			sys = preamble + "\n\n" + sys
		} else {
			sys = preamble
		}
		hasActiveTools = true
	} else if len(req.Tools) > 0 && req.ToolChoice != nil && req.ToolChoice.Type == "none" {
		// Defence in depth again: the turn's own built-in tools are already
		// denied by the argv restriction in runAgyWith (#1308), and with no
		// active client tools parseToolResponse parses nothing.
		const noToolsNote = "Do not invoke any tools (neither client tools nor your own built-in tools); answer in plain text only."
		if sys != "" {
			sys = noToolsNote + "\n\n" + sys
		} else {
			sys = noToolsNote
		}
	}
	prompt = buildPrompt(sys, req.Messages)
	if hasActiveTools && prompt != "" {
		prompt += "\n\n" + formatToolFooter(tag, tools, req.ToolChoice)
	}
	return prompt, tag, allowed, hasActiveTools, nil
}

func (s *Server) countTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST required")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	var req messagesRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request is not JSON: "+err.Error())
		return
	}
	prompt, _, _, _, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	est := len(prompt) / 4
	if est < 1 {
		est = 1
	}
	writeJSON(w, http.StatusOK, map[string]int{"input_tokens": est})
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST required")
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid API key")
		return
	}
	var req messagesRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxRequestBytes))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request is not JSON: "+err.Error())
		return
	}
	prompt, tag, allowed, hasActiveTools, err := s.buildMessagesPrompt(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request carries no messages")
		return
	}
	model := modelid.TrimWindowMarker(req.Model)
	opts := agyOpts{
		model:      model,
		effort:     resolveEffort(model, req),
		jsonSchema: resolveJSONSchema(req, hasActiveTools),
		workDir:    s.WorkDir,
	}
	ctx, cancel := context.WithTimeout(r.Context(), turnTimeout)
	defer cancel()
	id := "msg_" + randHex(12)
	if req.Stream {
		// One event stream written as agy emits the answer: prose streams live
		// while any <tag> tool call or stop sequence is held back cleanly.
		turn := newStreamTurn(w, id, req.Model, tag, allowed, req.StopSequences)
		res, err := runAgyWith(ctx, s.Agy, opts, prompt, turn.delta)
		if err != nil {
			turn.fail(err)
			return
		}
		turn.done(res)
		return
	}
	res, err := runAgyWith(ctx, s.Agy, opts, prompt, nil)
	if err != nil {
		status, kind := classifyAgyError(err)
		writeError(w, status, kind, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, anthropicMessageWithTools(id, req.Model, res, tag, allowed, req.StopSequences))
}

// buildPrompt renders the request's turns as one prompt. A role prefix keeps
// multi-turn context legible to agy; a single user turn with no system prompt
// stays bare.
func buildPrompt(system string, msgs []message) string {
	var b strings.Builder
	if system != "" {
		b.WriteString("System instructions:\n" + system + "\n\n")
	}
	for _, m := range msgs {
		role := m.Role
		if role == "" {
			role = "user"
		}
		text := strings.TrimSpace(textOf(m.Content))
		if text == "" {
			continue
		}
		if len(msgs) == 1 && role == "user" && system == "" {
			b.WriteString(text)
			continue
		}
		b.WriteString(role + ": " + text + "\n\n")
	}
	return strings.TrimSpace(b.String())
}

// textOf flattens an Anthropic system value or message content — a string, or
// content blocks a client sent — into text. Prior tool_use and tool_result
// blocks preserve their names, ids, error status, and arguments so multi-turn
// tool loops stay coherent across requests.
func textOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []any:
		var parts []string
		for _, raw := range x {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch block["type"] {
			case "text":
				if t, ok := block["text"].(string); ok {
					parts = append(parts, t)
				}
			case "tool_use":
				name, _ := block["name"].(string)
				id, _ := block["id"].(string)
				if id != "" {
					parts = append(parts, "[tool call "+name+" id="+id+" "+compactJSON(block["input"])+"]")
				} else {
					parts = append(parts, "[tool call "+name+" "+compactJSON(block["input"])+"]")
				}
			case "tool_result":
				id, _ := block["tool_use_id"].(string)
				isErr, _ := block["is_error"].(bool)
				body := textOf(block["content"])
				switch {
				case id != "" && isErr:
					parts = append(parts, "[tool result tool_use_id="+id+" is_error=true] "+body)
				case id != "":
					parts = append(parts, "[tool result tool_use_id="+id+"] "+body)
				case isErr:
					parts = append(parts, "[tool result is_error=true] "+body)
				default:
					parts = append(parts, "[tool result] "+body)
				}
			case "image":
				// agy takes text; saying so keeps an image-only turn from
				// reading as a bare question the model confidently answers.
				media := nestedString(block, "source", "media_type")
				if media != "" {
					parts = append(parts, "[image ("+media+") omitted: this endpoint sends text only]")
				} else {
					parts = append(parts, "[image omitted: this endpoint sends text only]")
				}
			case "document":
				if nestedString(block, "source", "type") == "text" {
					if data := nestedString(block, "source", "data"); data != "" {
						parts = append(parts, data)
						continue
					}
				}
				media := nestedString(block, "source", "media_type")
				if media != "" {
					parts = append(parts, "[document ("+media+") omitted: this endpoint sends text only]")
				} else {
					parts = append(parts, "[document omitted: this endpoint sends text only]")
				}
			case "thinking", "redacted_thinking":
				// Internal model reasoning from an earlier turn is not replayed
				// as user-visible prompt prose.
			}
		}
		return strings.Join(parts, "\n")
	default:
		return compactJSON(v)
	}
}

func nestedString(m map[string]any, outer, inner string) string {
	sub, ok := m[outer].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := sub[inner].(string)
	return s
}

func compactJSON(v any) string {
	if v == nil {
		return ""
	}
	out, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(out)
}

// streamMessage is the message object agy's one-record stream-json input
// carries: the turn's prompt lives in its content, on stdin.
type streamMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// streamEvent is one line of agy's `--output-format stream-json` NDJSON. The
// terminal result event carries the turn's answer; init and step_update events
// arrive first and are skipped here.
type streamEvent struct {
	Event  string          `json:"event"`
	Result json.RawMessage `json:"result"`
	// A step_update carries its payload under its own key, not `result`: that is
	// where a turn's answer arrives while it is being written.
	Step json.RawMessage `json:"step_update"`
}

// readAgyStream reads agy's event stream as it arrives. Each agent_response
// delta is handed to onDelta the moment agy emits it, so a client sees the
// answer being written instead of waiting out the whole turn; the terminal
// result event carries the turn's usage and its final words.
func readAgyStream(r io.Reader, onDelta func(string)) (Result, bool, error) {
	var (
		res   Result
		found bool
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		switch ev.Event {
		case "step_update":
			if onDelta == nil {
				continue
			}
			var step struct {
				TextDelta string `json:"text_delta"`
			}
			if json.Unmarshal(ev.Step, &step) == nil && step.TextDelta != "" {
				onDelta(step.TextDelta)
			}
		case "result":
			if err := json.Unmarshal(ev.Result, &res); err != nil {
				return Result{}, false, fmt.Errorf("agy result event is not an object: %w", err)
			}
			found = true
		}
	}
	if err := sc.Err(); err != nil {
		return res, found, fmt.Errorf("read agy's stream: %w", err)
	}
	return res, found, nil
}

// termGrace is the time a cancelled turn's agy process group gets after SIGTERM
// before escalating to SIGKILL; killConfirm bounds the wait for ESRCH after
// SIGKILL. Together they finish well inside util.bridgeStop's 5s SIGTERM window
// so a bridge retirement confirms the whole child group gone before Serve exits.
var (
	termGrace   = 2 * time.Second
	killConfirm = 1 * time.Second
)

// reapGroup ensures every process left in a cancelled turn's group is gone
// before runAgy returns: if any descendant survived SIGTERM past termGrace,
// it escalates the whole group to SIGKILL and waits for ESRCH.
func reapGroup(pgid int, cancelNano int64) {
	var grace time.Duration
	if cancelNano > 0 {
		grace = termGrace - time.Since(time.Unix(0, cancelNano))
	}
	if waitGroupGone(pgid, grace) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	waitGroupGone(pgid, killConfirm)
}

func waitGroupGone(pgid int, d time.Duration) bool {
	if pgid <= 0 {
		return true
	}
	deadline := time.Now().Add(d)
	for {
		if proc.ProbeGroup(pgid) == proc.Gone {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// runAgy is one non-interactive turn with default options. Kept as a thin
// wrapper around runAgyWith for callers and tests that pass only a model.
func runAgy(ctx context.Context, agy, model, prompt string, onDelta func(string)) (Result, error) {
	return runAgyWith(ctx, agy, agyOpts{model: model}, prompt, onDelta)
}

// agyTurnSettings is the turn's enforced tool policy. Strict toolPermission
// overrides any user settings.json always-proceed, and the deny list closes
// every action class agy's permission schema admits: command, read_file,
// write_file, read_url, execute_url and mcp (its documented precedence is
// Deny > Ask > Allow; unsandboxed is deprecated). A prompt-injected
// instruction therefore cannot run a command, edit a file, read one
// (~/.config/ccmorph holds every profile's credentials), fetch or execute a
// URL, or call an MCP tool — the turn is a text backend, and the only way a
// tool call leaves it is the <tag> protocol the client parses.
//
// The issue's first choice, --mode plan, cannot carry this restriction: agy
// reports plan mode has no effect while --disable-slash-commands is set (the
// adapter passes that flag so a slash in the caller's prompt stays literal),
// and agy's headless stream-json path executes writes in the same turn as the
// plan it stages (google-antigravity/antigravity-cli#1181). The documented
// fallback is what ships: --sandbox plus this deny list.
const agyTurnSettings = `{"toolPermission":"strict","permissions":{"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}}`

// agyEnv is the environment one agy turn gets: an allowlist, never the
// bridge's environment. HOME, PATH, TMPDIR and the locale names are what a CLI
// needs to start; AGY_*, ANTIGRAVITY_* and XDG_CONFIG_HOME are agy's own
// configuration knobs (AGY_ADC_AUTH, AGY_CLI_*, AGY_LLM_GATEWAY_MODELS,
// ANTIGRAVITY_DISABLE_EMBEDDED_RIPGREP). Everything else stays with the
// bridge — its inbound key (CCMORPH_AGY_KEY) and any profile credential in its
// environment included (REVIEW.md kinds 1 and 2).
func agyEnv() []string {
	env := make([]string, 0, 16)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "HOME" || name == "PATH" || name == "TMPDIR" || name == "LANG" ||
			name == "XDG_CONFIG_HOME" ||
			strings.HasPrefix(name, "LC_") ||
			strings.HasPrefix(name, "AGY_") ||
			strings.HasPrefix(name, "ANTIGRAVITY_") {
			env = append(env, kv)
		}
	}
	return env
}

// runAgyWith is one non-interactive agy turn. The prompt travels on stdin as
// one stream-json record: argv is visible in the process table to every local
// user for the whole turn, so conversation content never goes there. onDelta,
// when set, receives agy's answer as it is written; a non-zero exit or a
// result that is not SUCCESS carries agy's own words: the caller sees the same
// refusal the CLI printed, never a bare status code.
func runAgyWith(ctx context.Context, agy string, opts agyOpts, prompt string, onDelta func(string)) (Result, error) {
	input, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": streamMessage{Role: "user", Content: prompt},
	})
	if err != nil {
		return Result{}, fmt.Errorf("encode this turn's prompt: %w", err)
	}
	// -p= is one token: a bare -p takes the next argument as its prompt, and
	// the empty form sends print mode to stdin for its one turn. --sandbox and
	// the settings policy are this turn's enforced restriction: agy's own
	// tools stay disarmed whatever the prompt text says (#1308), and strict
	// toolPermission keeps a user's always-proceed from re-arming them.
	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--disable-slash-commands",
		"--sandbox",
		"--settings", agyTurnSettings,
	}
	if opts.model != "" {
		args = append(args, "--model", opts.model)
	}
	if opts.effort != "" {
		args = append(args, "--effort", opts.effort)
	}
	if opts.jsonSchema != "" {
		args = append(args, "--json-schema", opts.jsonSchema)
	}
	args = append(args, "-p=")
	var cancelAt atomic.Int64
	cmd := exec.CommandContext(ctx, agy, args...)
	// The bridge's environment can hold the inbound key and a profile
	// credential; neither belongs to agy or the tools it runs.
	cmd.Env = agyEnv()
	if opts.workDir != "" {
		cmd.Dir = opts.workDir
	}
	// A cancelled turn takes agy's own tool processes with it, or they keep
	// spending the profile's quota after bridge-stop. Cancel sends SIGTERM to
	// the group, WaitDelay bounds the direct child and pipes, and reapGroup
	// escalates any surviving group member to SIGKILL and confirms ESRCH before
	// this handler returns.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		cancelAt.Store(time.Now().UnixNano())
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = termGrace
	cmd.Stdin = bytes.NewReader(append(input, '\n'))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, fmt.Errorf("read agy's stream: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start agy: %w", err)
	}
	pgid := cmd.Process.Pid
	res, found, readErr := readAgyStream(stdout, onDelta)
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		reapGroup(pgid, cancelAt.Load())
	}
	if readErr != nil {
		return res, readErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(res.Error)
		}
		if msg == "" {
			msg = waitErr.Error()
		}
		return Result{}, errors.New(msg)
	}
	if !found {
		return Result{}, errors.New("agy stream carried no result event")
	}
	if res.Status != "SUCCESS" {
		if res.Error != "" {
			return res, fmt.Errorf("agy reported %s: %s", res.Status, res.Error)
		}
		return res, fmt.Errorf("agy reported %s", res.Status)
	}
	return res, nil
}

// classifyAgyError maps agy CLI error text and AGY_ERROR JSON codes to the
// matching Anthropic HTTP status and error type so Claude Code handles rate
// limits, auth expiry, bad models, and overload with its native behavior.
func classifyAgyError(err error) (int, string) {
	msg := err.Error()
	if _, raw, ok := strings.Cut(msg, "AGY_ERROR:"); ok {
		var ae struct {
			ShortError string `json:"short_error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &ae) == nil {
			switch strings.ToUpper(ae.ShortError) {
			case "RESOURCE_EXHAUSTED":
				return http.StatusTooManyRequests, "rate_limit_error"
			case "UNAUTHENTICATED":
				return http.StatusUnauthorized, "authentication_error"
			case "INVALID_ARGUMENT":
				return http.StatusBadRequest, "invalid_request_error"
			case "UNAVAILABLE":
				return 529, "overloaded_error"
			}
		}
	}
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "resource_exhausted") ||
		strings.Contains(low, "quota reached") ||
		strings.Contains(low, "quota exhausted") ||
		strings.Contains(low, "rate limit") ||
		strings.Contains(low, "too many requests"):
		return http.StatusTooManyRequests, "rate_limit_error"
	case strings.Contains(low, "unauthenticated") ||
		strings.Contains(low, "not logged in"):
		return http.StatusUnauthorized, "authentication_error"
	case strings.Contains(low, "invalid_argument") ||
		strings.Contains(low, "unknown model") ||
		strings.Contains(low, "invalid model") ||
		strings.Contains(low, "is not available") ||
		strings.Contains(low, "context length"):
		return http.StatusBadRequest, "invalid_request_error"
	case strings.Contains(low, "unavailable") ||
		strings.Contains(low, "overloaded"):
		return 529, "overloaded_error"
	default:
		return http.StatusBadGateway, "api_error"
	}
}

func usagePayload(res Result) map[string]int {
	u := map[string]int{
		"input_tokens":  res.Usage.InputTokens,
		"output_tokens": res.Usage.OutputTokens,
	}
	if res.Usage.CacheReadTokens > 0 {
		u["cache_read_input_tokens"] = res.Usage.CacheReadTokens
	}
	return u
}

func anthropicMessage(id, model string, res Result) map[string]any {
	return anthropicMessageWithTools(id, model, res, "", nil, nil)
}

func anthropicMessageWithTools(id, model string, res Result, tag string, allowed map[string]bool, stops []string) map[string]any {
	raw := res.Response
	// If a stop sequence appears before the first tool open tag, stop there
	// identically to the streaming path.
	tagIdx := -1
	if tag != "" {
		tagIdx = strings.Index(raw, "<"+tag+">")
	}
	trimmed, matched := applyStopSequences(raw, stops)
	if matched != "" && (tagIdx < 0 || len(trimmed) < tagIdx) {
		return map[string]any{
			"id":            id,
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       []map[string]any{{"type": "text", "text": trimmed}},
			"stop_reason":   "stop_sequence",
			"stop_sequence": matched,
			"usage":         usagePayload(res),
		}
	}

	prose, calls := parseToolResponse(raw, tag, allowed)
	content := make([]map[string]any, 0, 1+len(calls))
	stopReason := "end_turn"
	var stopSeq any

	if len(calls) > 0 {
		if prose != "" {
			content = append(content, map[string]any{"type": "text", "text": prose})
		}
		for _, c := range calls {
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    c.ID,
				"name":  c.Name,
				"input": c.Input,
			})
		}
		stopReason = "tool_use"
	} else {
		if matched != "" {
			stopReason = "stop_sequence"
			stopSeq = matched
			raw = trimmed
		}
		content = append(content, map[string]any{"type": "text", "text": raw})
	}
	return map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": stopSeq,
		"usage":         usagePayload(res),
	}
}

// streamTurn writes one Anthropic event stream as agy produces the turn. Its
// headers go out with the first emitted block, so a turn that fails before
// writing anything still answers as a normal JSON error with the right status.
// When tools or stop_sequences are active, a small lookahead buffer holds back
// partial tag/stop prefixes so tool markup never leaks as prose text_delta.
type streamTurn struct {
	w       http.ResponseWriter
	flush   http.Flusher
	id      string
	model   string
	tag     string
	openTag string
	allowed map[string]bool
	stops   []string
	needles []string

	msgOpen     bool
	textOpen    bool
	blockIdx    int
	sawDelta    bool
	capturing   bool
	stopped     bool
	matchedStop string
	pending     strings.Builder
	captured    strings.Builder
}

func newStreamTurn(w http.ResponseWriter, id, model, tag string, allowed map[string]bool, stops []string) *streamTurn {
	flush, _ := w.(http.Flusher)
	t := &streamTurn{
		w:       w,
		flush:   flush,
		id:      id,
		model:   model,
		tag:     tag,
		allowed: allowed,
		stops:   stops,
	}
	if tag != "" {
		t.openTag = "<" + tag + ">"
		t.needles = append(t.needles, t.openTag)
	}
	for _, st := range stops {
		if st != "" {
			t.needles = append(t.needles, st)
		}
	}
	return t
}

func (s *streamTurn) send(event string, payload any) {
	data, _ := json.Marshal(payload)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	if s.flush != nil {
		s.flush.Flush()
	}
}

func (s *streamTurn) beginMessage() {
	if s.msgOpen {
		return
	}
	s.msgOpen = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
	s.send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]int{"input_tokens": 0, "output_tokens": 0},
	}})
}

func (s *streamTurn) openTextBlock() {
	s.beginMessage()
	if s.textOpen {
		return
	}
	s.textOpen = true
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": s.blockIdx,
		"content_block": map[string]any{"type": "text", "text": ""}})
}

func (s *streamTurn) emitText(text string) {
	if text == "" {
		return
	}
	s.openTextBlock()
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.blockIdx,
		"delta": map[string]any{"type": "text_delta", "text": text}})
}

func (s *streamTurn) closeTextBlock() {
	if !s.textOpen {
		return
	}
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIdx})
	s.textOpen = false
	s.blockIdx++
}

func (s *streamTurn) emitToolCall(c toolCall) {
	s.beginMessage()
	s.closeTextBlock()
	s.send("content_block_start", map[string]any{
		"type":  "content_block_start",
		"index": s.blockIdx,
		"content_block": map[string]any{
			"type":  "tool_use",
			"id":    c.ID,
			"name":  c.Name,
			"input": map[string]any{},
		},
	})
	s.send("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": s.blockIdx,
		"delta": map[string]any{
			"type":         "input_json_delta",
			"partial_json": string(c.Input),
		},
	})
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.blockIdx})
	s.blockIdx++
}

func (s *streamTurn) delta(text string) {
	if text == "" || s.stopped {
		return
	}
	s.sawDelta = true
	if len(s.needles) == 0 {
		s.emitText(text)
		return
	}
	if s.capturing {
		s.captured.WriteString(text)
		return
	}
	s.pending.WriteString(text)
	buf := s.pending.String()

	// Check for the earliest stop sequence or tool open tag in buf.
	tagIdx := -1
	if s.openTag != "" {
		tagIdx = strings.Index(buf, s.openTag)
	}
	trimmed, matched := applyStopSequences(buf, s.stops)
	if matched != "" && (tagIdx < 0 || len(trimmed) < tagIdx) {
		s.emitText(trimmed)
		s.pending.Reset()
		s.stopped = true
		s.matchedStop = matched
		return
	}
	if tagIdx >= 0 {
		// Hold the tail from the start of the open tag (plus any immediately
		// preceding fence line already inside pending) until done() parses it.
		s.emitText(buf[:tagIdx])
		s.pending.Reset()
		s.capturing = true
		s.captured.WriteString(buf[tagIdx:])
		return
	}
	hold := partialSuffixLen(buf, s.needles)
	if flushLen := len(buf) - hold; flushLen > 0 {
		s.emitText(buf[:flushLen])
		s.pending.Reset()
		s.pending.WriteString(buf[flushLen:])
	}
}

func (s *streamTurn) done(res Result) {
	var rem string
	switch {
	case !s.sawDelta:
		// A turn that emitted no delta events carries its answer only in the
		// terminal result: process it now rather than close an empty block.
		rem = res.Response
	case !s.stopped:
		rem = s.pending.String() + s.captured.String()
	}

	prose, calls := parseToolResponse(rem, s.tag, s.allowed)
	stopReason := "end_turn"
	var stopSeq any

	if len(calls) > 0 {
		if prose != "" {
			s.emitText(prose)
		}
		for _, c := range calls {
			s.emitToolCall(c)
		}
		stopReason = "tool_use"
	} else {
		if !s.stopped && rem != "" {
			trimmed, matched := applyStopSequences(rem, s.stops)
			if matched != "" {
				rem = trimmed
				s.matchedStop = matched
			}
		}
		if s.matchedStop != "" {
			stopReason = "stop_sequence"
			stopSeq = s.matchedStop
		}
		if rem != "" {
			s.emitText(rem)
		} else if !s.msgOpen {
			s.openTextBlock()
		}
		s.closeTextBlock()
	}

	s.send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSeq},
		"usage": usagePayload(res),
	})
	s.send("message_stop", map[string]any{"type": "message_stop"})
}

// fail ends the stream with the Anthropic error event when it had begun, and
// answers a classified JSON error before that: a client reading events never
// mistakes a broken turn for an empty answer.
func (s *streamTurn) fail(err error) {
	status, kind := classifyAgyError(err)
	if !s.msgOpen {
		writeError(s.w, status, kind, err.Error())
		return
	}
	s.send("error", map[string]any{"type": "error",
		"error": map[string]string{"type": kind, "message": err.Error()}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers with the Anthropic error envelope, so a client's own
// error reader shows agy's words.
func writeError(w http.ResponseWriter, status int, kind, msg string) {
	writeJSON(w, status, map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": msg}})
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "0"
	}
	return hex.EncodeToString(b)
}
