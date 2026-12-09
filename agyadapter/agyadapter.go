// Package agyadapter serves the Anthropic Messages API from the Antigravity
// `agy` CLI, so a ccmorph profile can route Claude Code, the router and Remote
// Control at agy exactly as they route at any other gateway.
//
// One HTTP request is one agy turn: the request's system prompt and messages
// become the turn's prompt, which rides stdin as one stream-json record rather
// than argv, and agy's answer becomes an Anthropic message. A streaming client
// reads agy's own deltas as they are written; its terminal result closes the
// stream with the turn's usage. Tools run inside agy; a client's tool_use
// blocks are described to agy as text rather than executed by the caller, which
// is the one documented difference from a real Anthropic endpoint.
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
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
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
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// Server answers Anthropic requests from agy turns. Agy is the CLI to run, and
// Key, when set, must match the caller's x-api-key or bearer token.
type Server struct {
	Agy string
	Key string
}

// turnTimeout bounds one turn: an agentic turn may run many tools, and no
// caller waits forever.
const turnTimeout = 15 * time.Minute

// Handler routes the two endpoints Claude Code and ccmorph's readers use.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/models", s.models)
	mux.HandleFunc("/v1/messages", s.messages)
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

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "auth", "invalid API key")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	list, err := util.AgyModels(ctx, s.Agy)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "agy models failed: "+err.Error())
		return
	}
	rows := make([]Model, 0, len(list))
	for _, m := range list {
		rows = append(rows, Model{
			ID:                 m.ID,
			Object:             "model",
			DisplayName:        m.Name,
			SupportedEndpoints: []string{"/v1/messages"},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": rows, "has_more": false})
}

// messagesRequest is the part of an Anthropic request this adapter reads.
type messagesRequest struct {
	Model     string    `json:"model"`
	System    any       `json:"system"`
	Messages  []message `json:"messages"`
	MaxTokens int       `json:"max_tokens"`
	Stream    bool      `json:"stream"`
}

type message struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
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
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request is not JSON: "+err.Error())
		return
	}
	prompt := buildPrompt(textOf(req.System), req.Messages)
	if prompt == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "request carries no messages")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), turnTimeout)
	defer cancel()
	id := "msg_" + randHex()
	if req.Stream {
		// One event stream written as agy emits the answer: the phone shows the
		// turn being written rather than a spinner until it ends.
		turn := newStreamTurn(w, id, req.Model)
		res, err := runAgy(ctx, s.Agy, req.Model, prompt, turn.delta)
		if err != nil {
			turn.fail(err)
			return
		}
		turn.done(res)
		return
	}
	res, err := runAgy(ctx, s.Agy, req.Model, prompt, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, anthropicMessage(id, req.Model, res))
}

// buildPrompt renders the request's turns as one prompt. A role prefix keeps
// multi-turn context legible to agy; a single user turn stays bare.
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
		if len(msgs) == 1 && role == "user" {
			b.WriteString(text)
			continue
		}
		b.WriteString(role + ": " + text + "\n\n")
	}
	return strings.TrimSpace(b.String())
}

// textOf flattens an Anthropic system value or message content — a string, or
// blocks a client sent — into text. Tools are named, not executed: the caller's
// tool_use becomes a line agy can answer, and a tool_result is its answer.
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
				parts = append(parts, "[tool call "+name+" "+compactJSON(block["input"])+"]")
			case "tool_result":
				parts = append(parts, "[tool result] "+textOf(block["content"]))
			case "image":
				// agy takes text; saying so keeps an image-only turn from
				// reading as a bare question the model confidently answers.
				parts = append(parts, "[image omitted: this endpoint sends text only]")
			}
		}
		return strings.Join(parts, "\n")
	default:
		return compactJSON(v)
	}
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

// runAgy is one non-interactive turn. The prompt travels on stdin as one
// stream-json record: argv is visible in the process table to every local user
// for the whole turn, so conversation content never goes there. onDelta, when
// set, receives agy's answer as it is written; a non-zero exit or a result that
// is not SUCCESS carries agy's own words: the caller sees the same refusal the
// CLI printed, never a bare status code.
func runAgy(ctx context.Context, agy, model, prompt string, onDelta func(string)) (Result, error) {
	input, err := json.Marshal(map[string]any{
		"event":   "user",
		"message": streamMessage{Role: "user", Content: prompt},
	})
	if err != nil {
		return Result{}, fmt.Errorf("encode this turn's prompt: %w", err)
	}
	// -p= is one token: a bare -p takes the next argument as its prompt, and
	// the empty form sends print mode to stdin for its one turn.
	args := []string{"--input-format", "stream-json", "--output-format", "stream-json"}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "-p=")
	var cancelAt atomic.Int64
	cmd := exec.CommandContext(ctx, agy, args...)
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

func anthropicMessage(id, model string, res Result) map[string]any {
	return map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       []map[string]any{{"type": "text", "text": res.Response}},
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"usage": map[string]int{
			"input_tokens":  res.Usage.InputTokens,
			"output_tokens": res.Usage.OutputTokens,
		},
	}
}

// streamTurn writes one Anthropic event stream as agy produces the turn. Its
// headers go out with the first delta, so a turn that fails before writing
// anything still answers as a normal JSON error.
type streamTurn struct {
	w     http.ResponseWriter
	flush http.Flusher
	id    string
	model string
	open  bool
	wrote bool
}

func newStreamTurn(w http.ResponseWriter, id, model string) *streamTurn {
	flush, _ := w.(http.Flusher)
	return &streamTurn{w: w, flush: flush, id: id, model: model}
}

func (s *streamTurn) send(event string, payload any) {
	data, _ := json.Marshal(payload)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, data)
	if s.flush != nil {
		s.flush.Flush()
	}
}

func (s *streamTurn) begin() {
	if s.open {
		return
	}
	s.open = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
	s.send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{},
		"stop_reason": nil, "usage": map[string]int{"input_tokens": 0, "output_tokens": 0},
	}})
	s.send("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""}})
}

func (s *streamTurn) delta(text string) {
	if text == "" {
		return
	}
	s.begin()
	s.wrote = true
	s.send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "text_delta", "text": text}})
}

func (s *streamTurn) done(res Result) {
	s.begin()
	// A turn that emitted no delta events carries its answer only in the
	// terminal result: write it now rather than close an empty block.
	if !s.wrote && res.Response != "" {
		s.delta(res.Response)
	}
	s.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	s.send("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn"},
		"usage": map[string]int{"input_tokens": res.Usage.InputTokens, "output_tokens": res.Usage.OutputTokens}})
	s.send("message_stop", map[string]any{"type": "message_stop"})
}

// fail ends the stream with the Anthropic error event when it had begun, and
// answers a plain 502 before that: a client reading events never mistakes a
// broken turn for an empty answer.
func (s *streamTurn) fail(err error) {
	if !s.open {
		writeError(s.w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	s.send("error", map[string]any{"type": "error",
		"error": map[string]string{"type": "api_error", "message": err.Error()}})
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

func randHex() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "0"
	}
	return hex.EncodeToString(b[:])
}
