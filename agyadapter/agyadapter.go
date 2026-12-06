// Package agyadapter serves the Anthropic Messages API from the Antigravity
// `agy` CLI, so a ccmorph profile can route Claude Code, the router and Remote
// Control at agy exactly as they route at any other gateway.
//
// One HTTP request is one agy turn: the request's system prompt and messages
// become the turn's prompt, which rides stdin as one stream-json record rather
// than argv, and agy's terminal result becomes an Anthropic message. Tools run
// inside agy; a client's tool_use blocks are described to agy as text rather
// than executed by the caller, which is the one documented difference from a
// real Anthropic endpoint.
package agyadapter

import (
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
	"syscall"
	"time"

	"github.com/akleizor/ccmorph/util"
)

// Model is one row of `agy models` in the listing's own shape: the id a
// request names and its display name.
type Model struct {
	ID          string `json:"id"`
	Object      string `json:"object"`
	DisplayName string `json:"display_name,omitempty"`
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
		rows = append(rows, Model{ID: m.ID, Object: "model", DisplayName: m.Name})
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
	res, err := runAgy(ctx, s.Agy, req.Model, prompt)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", err.Error())
		return
	}
	id := "msg_" + randHex()
	if req.Stream {
		writeStream(w, id, req.Model, res)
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
}

// parseStreamResult reads the terminal result event out of agy's stream-json
// output. A line that is not a JSON event is skipped: a diagnostic beside the
// stream does not carry the answer, and only the result event does.
func parseStreamResult(out []byte) (Result, error) {
	var (
		res   Result
		found bool
	)
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			continue
		}
		if ev.Event != "result" {
			continue
		}
		if err := json.Unmarshal(ev.Result, &res); err != nil {
			return Result{}, fmt.Errorf("agy result event is not an object: %w", err)
		}
		found = true
	}
	if !found {
		return Result{}, errors.New("agy stream carried no result event")
	}
	return res, nil
}

// runAgy is one non-interactive turn. The prompt travels on stdin as one
// stream-json record: argv is visible in the process table to every local user
// for the whole turn, so conversation content never goes there. A non-zero exit
// or a result that is not SUCCESS carries agy's own words: the caller sees the
// same refusal the CLI printed, never a bare status code.
func runAgy(ctx context.Context, agy, model, prompt string) (Result, error) {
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
	cmd := exec.CommandContext(ctx, agy, args...)
	// A cancelled turn takes agy's own tool processes with it, or they keep
	// spending the profile's quota after bridge-stop; WaitDelay bounds the
	// pipes a surviving grandchild could hold open.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = bytes.NewReader(append(input, '\n'))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	res, parseErr := parseStreamResult(out)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(res.Error)
		}
		if msg == "" {
			msg = err.Error()
		}
		return Result{}, errors.New(msg)
	}
	if parseErr != nil {
		return Result{}, parseErr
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

// writeStream emits the Anthropic event sequence for a turn agy already
// completed: this adapter runs agy non-interactively, so the text arrives in
// one piece and the events exist so streaming clients read a normal answer.
func writeStream(w http.ResponseWriter, id, model string, res Result) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flush, _ := w.(http.Flusher)
	send := func(event string, payload any) {
		data, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
		if flush != nil {
			flush.Flush()
		}
	}
	send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{},
		"stop_reason": nil, "usage": map[string]int{"input_tokens": res.Usage.InputTokens, "output_tokens": 0},
	}})
	send("content_block_start", map[string]any{"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""}})
	send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "text_delta", "text": res.Response}})
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": res.Usage.OutputTokens}})
	send("message_stop", map[string]any{"type": "message_stop"})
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
