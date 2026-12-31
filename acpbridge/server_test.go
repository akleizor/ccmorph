package acpbridge

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fakeCLI(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-acp")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func testBackend() Backend {
	return Backend{
		Name:           "fake",
		DisplayName:    "FakeCLI",
		DefaultBinary:  "fake-acp",
		BinaryFlag:     "bin",
		EffortConfigID: "thought_level",
		PrepareCommand: func(binary, _ string) (*exec.Cmd, error) {
			return exec.Command(binary, "acp", "--stdio"), nil
		},
		ListModels: func(ctx context.Context, binary string) (Catalog, error) {
			out, err := exec.CommandContext(ctx, binary, "models").Output()
			if err != nil {
				return Catalog{}, err
			}
			var rows []Model
			variants := make(map[string]string)
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if line == "" {
					continue
				}
				id, name, _ := strings.Cut(line, "\t")
				rows = append(rows, NewModel(id, name))
				if base, ok := strings.CutSuffix(id, "-high"); ok {
					variants[id] = base
				}
				if base, ok := strings.CutSuffix(id, "-low"); ok {
					variants[id] = base
				}
			}
			return Catalog{Models: rows, EffortVariants: variants}, nil
		},
		CanSysAppend: func(initRaw json.RawMessage) bool {
			var res struct {
				AgentCapabilities struct {
					Meta struct {
						SystemPromptAppend bool `json:"systemPromptAppend"`
					} `json:"_meta"`
				} `json:"agentCapabilities"`
			}
			return json.Unmarshal(initRaw, &res) == nil && res.AgentCapabilities.Meta.SystemPromptAppend
		},
		SessionNewMeta: func(sysAppend string, canSysAppend bool) map[string]any {
			meta := map[string]any{"disableBuiltInTools": true}
			if canSysAppend && sysAppend != "" {
				meta["systemPromptAppend"] = sysAppend
			}
			return meta
		},
	}
}

// acpFakeScript returns a POSIX sh script implementing `<cli> models` and a
// minimal `<cli> acp --stdio` JSON-RPC responder.
func acpFakeScript(replyText, thoughtText string, askPermission bool) string {
	permLine := ""
	if askPermission {
		permLine = `      printf '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"options":[{"optionId":"deny","kind":"reject_once"}]}}\n'` + "\n" +
			`      IFS= read -r perm_reply` + "\n" +
			`      printf '%s\n' "$perm_reply" >> "${ACP_TEST_LOG:-/dev/null}"` + "\n"
	}
	thoughtLine := ""
	if thoughtText != "" {
		thoughtLine = `      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" '` + thoughtText + `'` + "\n"
	}
	return `case "$1" in
  models)
    printf 'claude-sonnet-5-5\tClaude Sonnet 5.5\n'
    printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n'
    printf 'claude-sonnet-5-5-low\tClaude Sonnet 5.5 (Low)\n'
    exit 0
    ;;
esac
n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "${ACP_TEST_LOG:-/dev/null}"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}},"_meta":{"systemPromptAppend":true}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      n=$((n + 1))
      sid="sess-$n"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"%s","configOptions":[{"id":"thought_level","options":[{"value":"low"},{"value":"high"}]}],"models":{"currentModelId":"claude-sonnet-5-5"}}}\n' "$id" "$sid"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
` + permLine + thoughtLine + `      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" '` + replyText + `'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"usage_update","used":150,"size":1000000}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":50,"cachedReadTokens":20}}}\n' "$id"
      ;;
  esac
done`
}

func TestModelsAuthAndCountTokens(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Server{Backend: testBackend(), Binary: fakeCLI(t, acpFakeScript("OK", "", false)), Key: "test-k", BinaryID: "bin-1"}
	defer s.Close()
	h := s.Handler()

	// Health returns 200 with identity headers without auth.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Ccmorph-Core") != "bin-1" {
		t.Fatalf("/health: code=%d headers=%v", rec.Code, rec.Header())
	}

	// Missing key -> 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models unauth = %d, want 401", rec.Code)
	}

	// /v1/models returns catalog rows.
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", "test-k")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models = %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Data []Model `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 3 || list.Data[0].ID != "claude-sonnet-5-5" {
		t.Fatalf("unexpected /v1/models data: %+v", list.Data)
	}

	// /v1/models/{id} trims [1m] window marker.
	req = httptest.NewRequest(http.MethodGet, "/v1/models/claude-sonnet-5-5[1m]", nil)
	req.Header.Set("Authorization", "Bearer test-k")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models/[1m] = %d: %s", rec.Code, rec.Body.String())
	}

	// /v1/messages/count_tokens accepts gzip body.
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"hello world"}]}`))
	_ = zw.Close()
	req = httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", &gz)
	req.Header.Set("x-api-key", "test-k")
	req.Header.Set("Content-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"input_tokens"`) {
		t.Fatalf("count_tokens = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestMessagesBatchAndStreamingWithThinkingAndWindowCache(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Server{Backend: testBackend(), Binary: fakeCLI(t, acpFakeScript("Hello there", "pondering", true))}
	defer s.Close()
	h := s.Handler()

	// Batch request with thinking enabled + multimodal image attachment.
	body := `{"model":"claude-sonnet-5-5","thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch /v1/messages = %d: %s", rec.Code, rec.Body.String())
	}
	var msg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg["stop_reason"] != "end_turn" {
		t.Fatalf("stop_reason = %v", msg["stop_reason"])
	}
	blocks, _ := msg["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("expected thinking + text blocks, got %+v", blocks)
	}

	// Observed context window from usage_update.size surfaces in /v1/models.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models/claude-sonnet-5-5", nil))
	if !strings.Contains(rec.Body.String(), `"context_window":1000000`) {
		t.Fatalf("expected context_window 1000000 in %s", rec.Body.String())
	}

	// Streaming SSE request emits thinking_delta, signature_delta, text_delta, message_stop.
	sbody := `{"model":"claude-sonnet-5-5","stream":true,"thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":"stream me"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(sbody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("stream /v1/messages = %d: %s", rec.Code, rec.Body.String())
	}
	sse := rec.Body.String()
	for _, want := range []string{"event: message_start", "thinking_delta", "signature_delta", "text_delta", "Hello there", "event: message_stop"} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE missing %q:\n%s", want, sse)
		}
	}
}

func TestExtractSystemTextPolicy(t *testing.T) {
	t.Parallel()
	sys := []any{
		map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1; cch=abc"},
		map[string]any{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."},
		map[string]any{"type": "text", "text": "Custom user policy"},
	}
	native := extractSystemText(sys, false, nil)
	if strings.Contains(native, "billing-header") || strings.Contains(native, "Claude Code") || !strings.Contains(native, "Custom user policy") {
		t.Fatalf("native extractSystemText = %q", native)
	}
	appended := extractSystemText(sys, true, nil)
	if strings.Contains(appended, "billing-header") || !strings.Contains(appended, "Custom user policy") {
		t.Fatalf("append extractSystemText = %q", appended)
	}
}

func TestClassifyError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		status int
		kind   string
	}{
		{errors.New("RESOURCE_EXHAUSTED: quota exceeded"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("UNAUTHENTICATED: not logged in"), http.StatusUnauthorized, "authentication_error"},
		{errors.New("PERMISSION_DENIED"), http.StatusForbidden, "permission_error"},
		{errors.New("UNAVAILABLE: overloaded"), 529, "overloaded_error"},
		{errors.New("prompt is too long: 50000 tokens > 40000 maximum"), http.StatusBadRequest, "invalid_request_error"},
		{&acpRPCError{Code: -32602, Message: "bad param"}, http.StatusBadRequest, "invalid_request_error"},
		{errors.New("HTTP 429"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("code:429"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("worker returned status=429"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("stream failed: (429)"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("429: rate exceeded"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("429 quota"), http.StatusTooManyRequests, "rate_limit_error"},
		{errors.New("returned 4290 tokens"), http.StatusBadGateway, "api_error"},
		{errors.New("max 429"), http.StatusBadGateway, "api_error"},
	}
	for _, tc := range cases {
		st, kind := ClassifyError(tc.err)
		if st != tc.status || kind != tc.kind {
			t.Errorf("ClassifyError(%q) = (%d, %s), want (%d, %s)", tc.err, st, kind, tc.status, tc.kind)
		}
	}
}

func TestEmptyModelsReturnsJSONArrayNotNull(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &Server{Backend: testBackend(), Binary: fakeCLI(t, `exit 0`)}
	defer s.Close()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("empty /v1/models = %d %s, want data:[]", rec.Code, rec.Body.String())
	}
}
