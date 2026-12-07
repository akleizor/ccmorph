package agyadapter

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAgy writes a stand-in CLI that answers `models` and `-p` the way the
// real one does, plus one failure mode chosen by script.
func fakeAgy(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

const okScript = `case "$1" in
models) printf 'Fetching available models...\n'; printf 'gemini-4-carbon-low\tGemini 4 Carbon (Low)\n'; printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n';;
*) printf '%s' '{"conversation_id":"c1","status":"SUCCESS","response":"OK","usage":{"input_tokens":10,"output_tokens":2}}';;
esac`

// TestTurnKeepsAgyStdinOpen: agy treats a stdin at EOF as an interrupt and
// answers "interrupted" before the turn starts, so the adapter hands it a pipe
// that stays open; a /dev/null stdin — what a nil cmd.Stdin gives — must fail
// this test.
func TestTurnKeepsAgyStdinOpen(t *testing.T) {
	agy := fakeAgy(t, `if [ -c /dev/stdin ]; then
  printf '%s' '{"status":"ERROR","error":"interrupted"}'
  exit 0
fi
printf '%s' '{"status":"SUCCESS","response":"OK","usage":{"input_tokens":1,"output_tokens":1}}'`)
	res, err := runAgy(context.Background(), agy, "gemini-4-carbon-low", "hi")
	if err != nil {
		t.Fatalf("runAgy: %v", err)
	}
	if res.Response != "OK" {
		t.Fatalf("response = %q", res.Response)
	}
}

// TestPromptFlattensSystemAndTurns: a single user turn stays bare; a system
// prompt and multi-turn history keep role prefixes agy can read; a caller's
// tool_use becomes a line rather than an executed tool.
func TestPromptFlattensSystemAndTurns(t *testing.T) {
	single := buildPrompt("", []message{{Role: "user", Content: "hello"}})
	if single != "hello" {
		t.Fatalf("single turn = %q", single)
	}
	turns := buildPrompt("be terse", []message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "second"},
		{Role: "user", Content: []any{map[string]any{"type": "tool_result", "content": "ok"}}},
	})
	for _, want := range []string{"be terse", "user: first", "assistant: second", "[tool result] ok"} {
		if !strings.Contains(turns, want) {
			t.Fatalf("prompt %q does not carry %q", turns, want)
		}
	}
	tool := buildPrompt("", []message{{Role: "user", Content: []any{
		map[string]any{"type": "tool_use", "name": "read_file", "input": map[string]any{"path": "a"}},
	}}})
	if !strings.Contains(tool, "[tool call read_file") {
		t.Fatalf("tool_use was not described: %q", tool)
	}
}

// TestMessagesAnswersWithAnAnthropicMessage: the response is the shape
// Claude Code reads — content blocks, stop_reason, usage from agy's result.
func TestMessagesAnswersWithAnAnthropicMessage(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	body := `{"model":"gemini-4-carbon-low","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var msg struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "message" || msg.Role != "assistant" || len(msg.Content) != 1 || msg.Content[0].Text != "OK" {
		t.Fatalf("message = %+v", msg)
	}
	if msg.Usage.InputTokens != 10 || msg.Usage.OutputTokens != 2 {
		t.Fatalf("usage = %+v", msg.Usage)
	}
}

// TestStreamEmitsTheAnthropicSequence: a streaming client reads the same
// events a real endpoint sends, in order, ending with message_stop.
func TestStreamEmitsTheAnthropicSequence(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	var events []string
	for _, chunk := range strings.Split(rec.Body.String(), "\n\n") {
		if line, ok := strings.CutPrefix(chunk, "event: "); ok {
			name, _, _ := strings.Cut(line, "\n")
			events = append(events, name)
		}
	}
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if strings.Join(events, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v, want %v", events, want)
	}
}

// TestRefusalBecomesAnAnthropicError: agy's own words reach the client inside
// the error envelope, never a bare status.
func TestRefusalBecomesAnAnthropicError(t *testing.T) {
	agy := fakeAgy(t, `echo 'PERMISSION_DENIED (403): service disabled' >&2; exit 3`)
	s := &Server{Agy: agy}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "PERMISSION_DENIED") {
		t.Fatalf("error body %q", rec.Body.String())
	}
}

// TestKeyIsRequiredWhenSet: a loopback endpoint with a key refuses a caller
// that does not present it, on every route.
func TestKeyIsRequiredWhenSet(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript), Key: "k1"}
	for _, path := range []string{"/v1/models", "/v1/messages"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without key: status %d", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", "k1")
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("models with key: status %d: %s", rec.Code, rec.Body.String())
	}
}

// TestModelsListIsTheAnthropicShape: the listing rows say object=model and
// carry the display name, so ccmorph's picker reads it like any gateway.
func TestModelsListIsTheAnthropicShape(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var list struct {
		Data []struct {
			ID          string `json:"id"`
			Object      string `json:"object"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 2 || list.Data[0].Object != "model" || list.Data[0].DisplayName != "Gemini 4 Carbon (Low)" {
		t.Fatalf("listing = %+v", list.Data)
	}
}
