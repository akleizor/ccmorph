package agyadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "ccmorph-agyadapter-test-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdtemp test HOME: %v\n", err)
		os.Exit(1)
	}
	_ = os.Setenv("HOME", home)
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// fakeACPAgy writes a stub `agy` script that speaks ACP JSON-RPC on `agy acp --stdio`,
// records argv and every incoming JSON-RPC request to $AGY_ACP_LOG, injects a
// server-initiated session/request_permission request (to verify the adapter
// cancels it), streams thought + text chunks, and returns usage.
func fakeACPAgy(t *testing.T) (agy, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "acp.jsonl")
	t.Setenv("AGY_ACP_LOG", logPath)
	t.Setenv("AGY_ACP_ARGV", filepath.Join(dir, "argv.log"))
	t.Setenv("AGY_ACP_STARTS", filepath.Join(dir, "starts.log"))
	script := `if [ "$1" != "acp" ]; then
  echo "unexpected non-acp invocation: $*" >&2
  exit 2
fi
printf '%s\n' "$$" >> "$AGY_ACP_STARTS"
printf '%s\n' "$*" >> "$AGY_ACP_ARGV"
pending_prompt_id=""
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_ACP_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-acp-%s"}}\n' "$id" "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      pending_prompt_id="$id"
      # Ask the client for permission to run a built-in tool; the adapter must select reject_once.
      printf '%s\n' '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"tool":"run_command","options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"deny","kind":"reject_once"}]}}'
      ;;
    *'"id":99'*)
      # Once permission denial arrives, stream thought + answer and finish the prompt.
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Checking "}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"pixels."}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Red "}}}}'
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-acp","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"swatch"}}}}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":120,"outputTokens":5,"cachedReadTokens":80,"cachedWriteTokens":40,"thoughtTokens":12}}}\n' "$pending_prompt_id"
      ;;
  esac
done`
	return fakeAgy(t, script), logPath
}

func TestMultimodalImageAndPDFRouteThroughACP(t *testing.T) {
	agy, logPath := fakeACPAgy(t)
	workDir := t.TempDir()
	s := &Server{Agy: agy, WorkDir: workDir}
	t.Cleanup(s.Close)

	// Include a bare model + effort, a top-level base64 PNG, and a nested base64
	// PDF inside a tool_result (the exact shape Claude Code's Read tool sends for
	// binary files/images).
	body := `{
		"model": "claude-sonnet-5-5[1m]",
		"output_config": {"effort": "high"},
		"stream": true,
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Inspect the image and PDF"},
					{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
					{"type": "tool_result", "tool_use_id": "toolu_read_1", "content": [
						{"type": "document", "source": {"type": "base64", "media_type": "application/pdf", "data": "JVBERi0xLjQ="}}
					]}
				]
			}
		]
	}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	sse := rec.Body.String()
	for _, want := range []string{`"text":"Red "`, `"text":"swatch"`, `"cache_read_input_tokens":80`, `"output_tokens":5`} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE missing %q:\n%s", want, sse)
		}
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	for _, want := range []string{
		`"method":"initialize"`,
		`"method":"session/new"`,
		`"modelId":"claude-sonnet-5-5"`,
		`"configId":"thought_level"`,
		`"value":"high"`,
		`"type":"image"`,
		`"mimeType":"image/png"`,
		`"data":"iVBORw0KGgo="`,
		`"type":"resource"`,
		`"mimeType":"application/pdf"`,
		`"blob":"JVBERi0xLjQ="`,
		`"optionId":"deny"`,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("ACP log missing %q:\n%s", want, logText)
		}
	}
}

func TestCountTokensCountsMultimodalAttachments(t *testing.T) {
	s := &Server{Agy: fakeAgy(t, okScript)}
	body := `{"model":"claude-sonnet-5-5-low","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.InputTokens < 1000 {
		t.Fatalf("count_tokens for image = %s, want >= 1000", rec.Body.String())
	}
}

func TestVisibleThinkingAndWarmACPPool(t *testing.T) {
	agy, logPath := fakeACPAgy(t)
	workDir := t.TempDir()
	s := &Server{Agy: agy, WorkDir: workDir}
	t.Cleanup(s.Close)

	// 1. Streaming turn emits thinking_delta + signature_delta before text_delta,
	//    plus cache_creation_input_tokens from ACP cachedWriteTokens.
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"first"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("stream status %d: %s", rec.Code, rec.Body.String())
	}
	sse := rec.Body.String()
	for _, want := range []string{
		`"type":"thinking"`,
		`"thinking":"Checking "`,
		`"thinking":"pixels."`,
		`"type":"thinking_delta"`,
		`"signature":"agy-thought"`,
		`"type":"signature_delta"`,
		`"text":"Red "`,
		`"type":"text_delta"`,
		`"cache_creation_input_tokens":40`,
	} {
		if !strings.Contains(sse, want) {
			t.Fatalf("SSE missing %q:\n%s", want, sse)
		}
	}
	if strings.Index(sse, `"thinking_delta"`) > strings.Index(sse, `"text_delta"`) {
		t.Fatalf("thinking_delta must precede text_delta:\n%s", sse)
	}

	// 2. Second turn reuses the warm ACP worker (1 spawn, 2 session/new calls)
	//    and returns non-streaming thinking + text blocks.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"second"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("non-stream status %d: %s", rec2.Code, rec2.Body.String())
	}
	var msg struct {
		Content []struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature"`
			Text      string `json:"text"`
		} `json:"content"`
		Usage struct {
			CacheCreation int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 2 || msg.Content[0].Type != "thinking" || msg.Content[0].Thinking != "Checking pixels." || msg.Content[0].Signature != "agy-thought" || msg.Content[1].Type != "text" || msg.Content[1].Text != "Red swatch" {
		t.Fatalf("non-stream content = %+v", msg.Content)
	}
	if msg.Usage.CacheCreation != 40 {
		t.Fatalf("cache_creation_input_tokens = %d, want 40", msg.Usage.CacheCreation)
	}

	// 3. Thinking disabled suppresses thinking blocks while still returning text.
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-5-5-low","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"third"}]}`)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("disabled-thinking status %d: %s", rec3.Code, rec3.Body.String())
	}
	if strings.Contains(rec3.Body.String(), `"type":"thinking"`) {
		t.Fatalf("thinking block emitted when thinking.type=disabled: %s", rec3.Body.String())
	}

	// Verify warm pool: only 1 agy acp spawn across 3 turns, strict settings.json written,
	// and --include-default-customizations=false passed.
	startsRaw, err := os.ReadFile(os.Getenv("AGY_ACP_STARTS"))
	if err != nil {
		t.Fatal(err)
	}
	starts := strings.Split(strings.TrimSpace(string(startsRaw)), "\n")
	if len(starts) != 1 {
		t.Fatalf("warm ACP pool spawned %d workers for 3 sequential turns, want 1", len(starts))
	}
	argvRaw, err := os.ReadFile(os.Getenv("AGY_ACP_ARGV"))
	if err != nil {
		t.Fatal(err)
	}
	argvStr := string(argvRaw)
	if !strings.Contains(argvStr, "--cli_dir_name ccmorph-strict") || !strings.Contains(argvStr, "--include-default-customizations=false") {
		t.Fatalf("acp argv = %q, want --cli_dir_name ccmorph-strict and --include-default-customizations=false", argvStr)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	settingsRaw, err := os.ReadFile(filepath.Join(homeDir, ".gemini", "antigravity-cli", acpStrictCLIDirName, "settings.json"))
	if err != nil || !strings.Contains(string(settingsRaw), `"toolPermission":"strict"`) {
		t.Fatalf("strict ACP settings.json = %q (err=%v)", string(settingsRaw), err)
	}
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(logRaw), `"method":"session/new"`); got != 3 {
		t.Fatalf("session/new count = %d, want 3", got)
	}
}

func TestDocumentTitleAndContextPreserved(t *testing.T) {
	prompt, media := buildPromptWithMedia("", []message{
		{
			Role: "user",
			Content: []any{
				map[string]any{
					"type":    "document",
					"title":   "Spec.pdf",
					"context": "Design doc",
					"source": map[string]any{
						"type":       "base64",
						"media_type": "application/pdf",
						"data":       "JVBERi0xLjQ=",
					},
				},
			},
		},
	})
	if len(media) != 1 {
		t.Fatalf("media count = %d, want 1", len(media))
	}
	if !strings.Contains(prompt, "[document title=Spec.pdf]") || !strings.Contains(prompt, "[document context=Design doc]") {
		t.Fatalf("document metadata missing from prompt: %q", prompt)
	}
}

func TestACPWarningBannerMapsToAnthropicError(t *testing.T) {
	quotaChunk := "\n⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 58h0m26s.\n"
	cases := []struct {
		name      string
		chunks    []string
		result    string
		stream    bool
		wantCode  int
		wantTexts []string
	}{
		{
			name:      "quota_banner_non_stream",
			chunks:    []string{quotaChunk},
			result:    `{"stopReason":"end_turn"}`,
			stream:    false,
			wantCode:  http.StatusTooManyRequests,
			wantTexts: []string{`"type":"rate_limit_error"`, "Individual quota reached"},
		},
		{
			name:      "quota_banner_stream",
			chunks:    []string{quotaChunk},
			result:    `{"stopReason":"end_turn"}`,
			stream:    true,
			wantCode:  http.StatusTooManyRequests,
			wantTexts: []string{`"type":"rate_limit_error"`, "Individual quota reached"},
		},
		{
			name:      "retry_safety_banner_with_input_tokens",
			chunks:    []string{"\n⚠ agent executor error: blocked by content safety filters\n"},
			result:    `{"stopReason":"end_turn","usage":{"inputTokens":13082,"outputTokens":0,"cachedReadTokens":106228}}`,
			stream:    true,
			wantCode:  http.StatusBadGateway,
			wantTexts: []string{`"type":"api_error"`, "blocked by content safety filters"},
		},
		{
			name:      "real_reply_with_usage",
			chunks:    []string{"⚠ Handle with care"},
			result:    `{"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":4}}`,
			stream:    true,
			wantCode:  http.StatusOK,
			wantTexts: []string{"⚠ Handle with care"},
		},
		{
			name:      "real_reply_multi_chunk",
			chunks:    []string{"⚠ Note: ", "proceed"},
			result:    `{"stopReason":"end_turn"}`,
			stream:    true,
			wantCode:  http.StatusOK,
			wantTexts: []string{"⚠ Note: ", "proceed"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteString(`while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-warn"}}\n' "$id" ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
`)
			for _, ch := range tc.chunks {
				frame, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": "sid-warn",
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{
								"type": "text",
								"text": ch,
							},
						},
					},
				})
				b.WriteString("      printf '%s\\n' '" + strings.ReplaceAll(string(frame), "'", `'\''`) + "'\n")
			}
			b.WriteString(`      printf '{"jsonrpc":"2.0","id":%s,"result":` + tc.result + `}\n' "$id"
      ;;
  esac
done`)
			s := &Server{Agy: fakeAgy(t, b.String()), WorkDir: t.TempDir()}
			t.Cleanup(s.Close)
			body := fmt.Sprintf(`{"model":"gemini-4-carbon","stream":%v,"messages":[{"role":"user","content":"hi"}]}`, tc.stream)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.wantCode, rec.Body.String())
			}
			for _, want := range tc.wantTexts {
				if !strings.Contains(rec.Body.String(), want) {
					t.Fatalf("body missing %q:\n%s", want, rec.Body.String())
				}
			}
		})
	}
}

func TestPrewarmReusesWarmSessionOnFirstTurn(t *testing.T) {
	agy, logPath := fakeACPAgy(t)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	s.Prewarm(context.Background())

	body := `{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Red ") {
		t.Fatalf("first turn after prewarm failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	startsRaw, err := os.ReadFile(os.Getenv("AGY_ACP_STARTS"))
	if err != nil {
		t.Fatal(err)
	}
	if starts := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); starts != 1 {
		t.Fatalf("agy starts = %d, want 1 (prewarmed worker must be reused)", starts)
	}
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(logRaw), `"method":"session/new"`); n != 1 {
		t.Fatalf("session/new count = %d, want 1 (prewarmed session must be reused on first turn)", n)
	}
}

func TestPrewarmMidFlightAttachesAndHandlesCancellation(t *testing.T) {
	dir := t.TempDir()
	entered := filepath.Join(dir, "entered")
	gate := filepath.Join(dir, "gate")
	startsPath := filepath.Join(dir, "starts.log")
	t.Setenv("PREWARM_ENTERED", entered)
	t.Setenv("PREWARM_GATE", gate)
	t.Setenv("PREWARM_STARTS", startsPath)

	script := `printf '%s\n' "$$" >> "$PREWARM_STARTS"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      : > "$PREWARM_ENTERED"
      while [ ! -f "$PREWARM_GATE" ]; do sleep 0.02; done
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-warm"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-warm","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"warm-ok"}}}}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	prewarmDone := make(chan struct{})
	go func() {
		defer close(prewarmDone)
		s.Prewarm(context.Background())
	}()

	// Wait until Prewarm has entered session/new.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(entered); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prewarm never reached session/new")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Fire a turn that attaches to the in-flight prewarm, then cancel it before
	// prewarm finishes. It must not spawn a duplicate agy or leak the warm worker.
	reqCtx, cancel := context.WithCancel(context.Background())
	turn1Done := make(chan int, 1)
	go func() {
		body := `{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"cancel me"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(reqCtx)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		turn1Done <- rec.Code
	}()

	// Wait until Turn 1 has claimed p.warming, then cancel Turn 1.
	deadline = time.Now().Add(5 * time.Second)
	for {
		s.pool.mu.Lock()
		claimed := s.pool.warmWaiter
		s.pool.mu.Unlock()
		if claimed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("turn 1 never attached to in-flight prewarm")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-turn1Done

	// Release the prewarm gate; because Turn 1 abandoned it, Prewarm must park
	// the finished warm worker in p.idle for Turn 2 to reuse.
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-prewarmDone

	body := `{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"reuse me"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "warm-ok") {
		t.Fatalf("turn 2 after cancelled prewarm waiter failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	startsRaw, err := os.ReadFile(startsPath)
	if err != nil {
		t.Fatal(err)
	}
	if starts := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); starts != 1 {
		t.Fatalf("agy starts = %d, want 1 (no duplicate spawn when attaching or cancelling)", starts)
	}
}

func TestStatefulACPSessionReusesSessionIDAcrossToolLoopAndResetsOnDivergence(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	t.Setenv("STATEFUL_LOG", logPath)

	s := &Server{WorkDir: t.TempDir()}
	tag := s.toolTag()
	toolCallChunk, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "sid-1",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content": map[string]any{
					"type": "text",
					"text": fmt.Sprintf(`<%s>{"name":"Read","input":{"path":"/etc/hosts"}}</%s>`, tag, tag),
				},
			},
		},
	})
	finalChunk, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "sid-1",
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content": map[string]any{
					"type": "text",
					"text": "localhost found",
				},
			},
		},
	})
	script := `sess_n=0
turn_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$STATEFUL_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      turn_n=$((turn_n + 1))
      if [ "$turn_n" -eq 1 ]; then
        printf '%s\n' '` + strings.ReplaceAll(string(toolCallChunk), "'", `'\''`) + `'
      else
        printf '%s\n' '` + strings.ReplaceAll(string(finalChunk), "'", `'\''`) + `'
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
      ;;
  esac
done`
	s.Agy = fakeAgy(t, script)
	t.Cleanup(s.Close)

	toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

	// Turn 1: initial request produces a streamed tool_use block.
	turn1Body := fmt.Sprintf(`{"model":"claude-opus-5-5","output_config":{"effort":"high"},"system":"UNIQUE_SYS_MARKER","tools":%s,"stream":true,"messages":[{"role":"user","content":"UNIQUE_U1_MARKER"}]}`, toolsJSON)
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(turn1Body)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	// Extract the tool_use id emitted to the client on Turn 1.
	var toolID string
	for _, line := range strings.Split(rec1.Body.String(), "\n") {
		raw, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type         string `json:"type"`
			ContentBlock struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"content_block"`
		}
		if json.Unmarshal([]byte(raw), &ev) == nil && ev.Type == "content_block_start" && ev.ContentBlock.Type == "tool_use" {
			toolID = ev.ContentBlock.ID
			break
		}
	}
	if toolID == "" {
		t.Fatalf("turn 1 emitted no tool_use block:\n%s", rec1.Body.String())
	}

	// Turn 2: exact continuation with thinking + tool_use echoed back and a new tool_result.
	turn2Body := fmt.Sprintf(`{
		"model":"claude-opus-5-5",
		"output_config":{"effort":"high"},
		"system":"UNIQUE_SYS_MARKER",
		"tools":%s,
		"stream":true,
		"messages":[
			{"role":"user","content":"UNIQUE_U1_MARKER"},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"internal","signature":"agy-thought"},
				{"type":"tool_use","id":%q,"name":"Read","input":{"path":"/etc/hosts"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":%q,"content":"127.0.0.1 localhost"}
			]}
		]
	}`, toolsJSON, toolID, toolID)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(turn2Body)))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "localhost found") {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}

	// Turn 3: diverged history (e.g. /compact or new system prompt) must open a fresh session/new.
	turn3Body := fmt.Sprintf(`{"model":"claude-opus-5-5","output_config":{"effort":"high"},"system":"COMPACTED_SYS","tools":%s,"stream":true,"messages":[{"role":"user","content":"Fresh summary"}]}`, toolsJSON)
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(turn3Body)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d: %s", rec3.Code, rec3.Body.String())
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var sessionNews int
	var promptLines []string
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		if strings.Contains(line, `"method":"session/new"`) {
			sessionNews++
		}
		if strings.Contains(line, `"method":"session/prompt"`) {
			promptLines = append(promptLines, line)
		}
	}
	if sessionNews != 2 {
		t.Fatalf("session/new count = %d, want 2 (Turn 1 creates sid-1, Turn 2 reuses sid-1, Turn 3 creates sid-2):\n%s", sessionNews, rawLog)
	}
	if len(promptLines) != 3 {
		t.Fatalf("session/prompt count = %d, want 3", len(promptLines))
	}
	if !strings.Contains(promptLines[1], `"sessionId":"sid-1"`) {
		t.Fatalf("Turn 2 did not reuse sid-1: %s", promptLines[1])
	}
	if strings.Contains(promptLines[1], "UNIQUE_SYS_MARKER") || strings.Contains(promptLines[1], "UNIQUE_U1_MARKER") {
		t.Fatalf("Turn 2 re-sent full history instead of delta: %s", promptLines[1])
	}
	if !strings.Contains(promptLines[1], "127.0.0.1 localhost") {
		t.Fatalf("Turn 2 delta missing tool_result: %s", promptLines[1])
	}
	if !strings.Contains(promptLines[2], `"sessionId":"sid-2"`) || !strings.Contains(promptLines[2], "COMPACTED_SYS") {
		t.Fatalf("Turn 3 did not reset to fresh sid-2 with full prompt: %s", promptLines[2])
	}
}

// fullCapACPAgy writes a stub agy that advertises the same ACP capabilities as
// agy 1.5.29 (systemPrompt.append, close, resume, fork), logs every RPC to
// logPath, counts spawns in startsPath, tracks messageId per turn, and supports
// optional warning banners on configured turn numbers.
func fullCapACPAgy(t *testing.T, extraPromptCase string) (agy, logPath, startsPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "acp.jsonl")
	startsPath = filepath.Join(dir, "starts.log")
	statePath := filepath.Join(dir, "state.count")
	t.Setenv("FULLCAP_LOG", logPath)
	t.Setenv("FULLCAP_STARTS", startsPath)
	t.Setenv("FULLCAP_STATE", statePath)
	script := `printf '%s\n' "$$" >> "$FULLCAP_STARTS"
sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$FULLCAP_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s-%s"}}\n' "$id" "$$" "$sess_n"
      ;;
    *'"method":"session/fork"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-fork-%s-%s"}}\n' "$id" "$$" "$sess_n"
      ;;
    *'"method":"session/resume"'*|*'"method":"session/close"'*|*'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      turn_n=1
      if [ -f "$FULLCAP_STATE" ]; then
        turn_n=$(( $(cat "$FULLCAP_STATE") + 1 ))
      fi
      printf '%s' "$turn_n" > "$FULLCAP_STATE"
      ` + extraPromptCase + `
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","messageId":"msg-turn-%s","content":{"type":"text","text":"reply-%s"}}}}\n' "$turn_n" "$turn_n"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5000,"outputTokens":200,"cachedReadTokens":20000}}}\n' "$id"
      ;;
  esac
done`
	return fakeAgy(t, script), logPath, startsPath
}

func TestACPSystemPromptAppendAndDisableBuiltInTools(t *testing.T) {
	agy, logPath, startsPath := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	s.Prewarm(context.Background())

	rec := httptest.NewRecorder()
	body := `{"model":"claude-opus-5-5","system":"NATIVE_SYS_APPEND_MARKER","messages":[{"role":"user","content":"hello"}]}`
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "reply-1") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("worker starts = %d, want 1", n)
	}
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var newLines, closeLines, promptLines []string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		switch {
		case strings.Contains(l, `"method":"session/new"`):
			newLines = append(newLines, l)
		case strings.Contains(l, `"method":"session/close"`):
			closeLines = append(closeLines, l)
		case strings.Contains(l, `"method":"session/prompt"`):
			promptLines = append(promptLines, l)
		}
	}
	if len(closeLines) != 1 {
		t.Fatalf("expected unused prewarm session to be closed via session/close, got %d:\n%s", len(closeLines), logRaw)
	}
	if len(newLines) != 2 {
		t.Fatalf("session/new count = %d, want 2 (prewarm + real sys append):\n%s", len(newLines), logRaw)
	}
	if !strings.Contains(newLines[1], `"disableBuiltInTools":true`) || !strings.Contains(newLines[1], `"append":"NATIVE_SYS_APPEND_MARKER"`) {
		t.Fatalf("second session/new missing disableBuiltInTools or systemPrompt.append: %s", newLines[1])
	}
	if len(promptLines) != 1 || strings.Contains(promptLines[0], "NATIVE_SYS_APPEND_MARKER") {
		t.Fatalf("session/prompt duplicated system prompt instead of relying on systemPrompt.append: %v", promptLines)
	}
}

func TestACPWarningBannerPreservesWarmWorker(t *testing.T) {
	warnCase := `if [ "$turn_n" -eq 1 ]; then
        printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n⚠ Individual quota reached.\n"}}}}'
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
        continue
      fi`
	agy, _, startsPath := fullCapACPAgy(t, warnCase)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	s.Prewarm(context.Background())

	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gemini-4-carbon","messages":[{"role":"user","content":"hi"}]}`)))
	if rec1.Code != http.StatusTooManyRequests {
		t.Fatalf("turn 1 status = %d, want 429: %s", rec1.Code, rec1.Body.String())
	}

	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gemini-4-carbon","messages":[{"role":"user","content":"hi again"}]}`)))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "reply-2") {
		t.Fatalf("turn 2 status = %d, want 200: %s", rec2.Code, rec2.Body.String())
	}

	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("worker starts = %d, want 1 (clean 429 warning banner must keep warm worker alive)", n)
	}
}

func TestACPMonotonicToolSearchAndRewindFork(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	readTool := `{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}`
	grepTool := `{"name":"Grep","description":"Search files","input_schema":{"type":"object","properties":{"pattern":{"type":"string"}}}}`

	// Turn 1: [Read]
	rec1 := httptest.NewRecorder()
	b1 := fmt.Sprintf(`{"model":"claude-opus-5-5","system":"SYS_A","tools":[%s],"messages":[{"role":"user","content":"U1_MSG"}]}`, readTool)
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}

	// Turn 2: ToolSearch adds Grep monotonically ([Read, Grep]); must reuse the SAME sessionId
	// and inject only Grep in the delta prompt.
	rec2 := httptest.NewRecorder()
	b2 := fmt.Sprintf(`{"model":"claude-opus-5-5","system":"SYS_A","tools":[%s,%s],"messages":[
		{"role":"user","content":"U1_MSG"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"U2_MSG"}
	]}`, readTool, grepTool)
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}

	// Turn 3: /rewind back to after reply-1 with a new user prompt U2_ALT;
	// must call session/fork referencing msg-turn-1 and send only U2_ALT.
	rec3 := httptest.NewRecorder()
	b3 := fmt.Sprintf(`{"model":"claude-opus-5-5","system":"SYS_A","tools":[%s,%s],"messages":[
		{"role":"user","content":"U1_MSG"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"U2_ALT"}
	]}`, readTool, grepTool)
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b3)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d: %s", rec3.Code, rec3.Body.String())
	}

	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var newCount int
	var forkLines, promptLines []string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		switch {
		case strings.Contains(l, `"method":"session/new"`):
			newCount++
		case strings.Contains(l, `"method":"session/fork"`):
			forkLines = append(forkLines, l)
		case strings.Contains(l, `"method":"session/prompt"`):
			promptLines = append(promptLines, l)
		}
	}
	if newCount != 1 {
		t.Fatalf("session/new count = %d, want 1 (monotonic ToolSearch + /rewind fork must not call session/new again):\n%s", newCount, logRaw)
	}
	if len(promptLines) != 3 {
		t.Fatalf("prompt count = %d, want 3", len(promptLines))
	}
	if strings.Contains(promptLines[1], "U1_MSG") || !strings.Contains(promptLines[1], "Grep") || !strings.Contains(promptLines[1], "U2_MSG") {
		t.Fatalf("turn 2 delta must inject newly added Grep + U2_MSG without U1_MSG: %s", promptLines[1])
	}
	if len(forkLines) != 1 || !strings.Contains(forkLines[0], `"messageId":"msg-turn-1"`) {
		t.Fatalf("turn 3 /rewind did not fork from msg-turn-1: %v", forkLines)
	}
	if !strings.Contains(promptLines[2], `"sid-fork-`) || strings.Contains(promptLines[2], "U1_MSG") || !strings.Contains(promptLines[2], "U2_ALT") {
		t.Fatalf("turn 3 prompt after fork unexpected: %s", promptLines[2])
	}
}

func TestACPPersistedSessionResumeAcrossRestartAndCalibratedCountTokens(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	storePath := filepath.Join(t.TempDir(), "sessions.json")

	// Server 1 runs Turn 1 in WorkDir A and shuts down.
	s1 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	b1 := `{"model":"claude-opus-5-5","system":"PERSIST_SYS","messages":[{"role":"user","content":"SECRET_FIRST_TURN"}]}`
	rec1 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("s1 turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	s1.Close()

	// Verify persisted JSON never leaks prompt text.
	storeBytes, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("session store not written: %v", err)
	}
	if strings.Contains(string(storeBytes), "SECRET_FIRST_TURN") || strings.Contains(string(storeBytes), "PERSIST_SYS") {
		t.Fatalf("session store leaked plaintext content: %s", storeBytes)
	}

	// Server 2 starts in a DIFFERENT WorkDir B using the same SessionStorePath.
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s2.Close)

	// Calibrated count_tokens for [U1, A1] should match agy's exact reported
	// input(5000) + cacheRead(20000) + output(200) = 25200.
	ctBody := `{"model":"claude-opus-5-5","system":"PERSIST_SYS","messages":[
		{"role":"user","content":"SECRET_FIRST_TURN"},
		{"role":"assistant","content":"reply-1"}
	]}`
	recCT := httptest.NewRecorder()
	s2.Handler().ServeHTTP(recCT, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(ctBody)))
	if recCT.Code != http.StatusOK {
		t.Fatalf("count_tokens status=%d: %s", recCT.Code, recCT.Body.String())
	}
	var ctOut struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(recCT.Body.Bytes(), &ctOut); err != nil || ctOut.InputTokens != 25200 {
		t.Fatalf("calibrated count_tokens = %d, want 25200 (body=%s)", ctOut.InputTokens, recCT.Body.String())
	}

	// Turn 2 on Server 2 must call session/resume with the persisted sessionId
	// and send ONLY the delta turn.
	b2 := `{"model":"claude-opus-5-5","system":"PERSIST_SYS","messages":[
		{"role":"user","content":"SECRET_FIRST_TURN"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"FOLLOWUP_AFTER_RESTART"}
	]}`
	rec2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("s2 turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	if n := strings.Count(string(logRaw), `"method":"session/resume"`); n != 1 {
		t.Fatalf("session/resume count = %d, want 1:\n%s", n, logRaw)
	}
	var resumeLine string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(l, `"method":"session/resume"`) {
			resumeLine = l
		}
	}
	if !strings.Contains(resumeLine, `"disableBuiltInTools":true`) || !strings.Contains(resumeLine, `"append":"PERSIST_SYS"`) {
		t.Fatalf("session/resume missing _meta disableBuiltInTools/systemPrompt.append: %s", resumeLine)
	}
	if n := strings.Count(string(logRaw), `"method":"session/new"`); n != 1 {
		t.Fatalf("session/new count = %d, want 1 across restart:\n%s", n, logRaw)
	}
	var promptLines []string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(l, `"method":"session/prompt"`) {
			promptLines = append(promptLines, l)
		}
	}
	if len(promptLines) != 2 || strings.Contains(promptLines[1], "SECRET_FIRST_TURN") || !strings.Contains(promptLines[1], "FOLLOWUP_AFTER_RESTART") {
		t.Fatalf("resumed turn 2 prompt unexpected: %v", promptLines)
	}
}

func TestBudgetTokensMappingServerToolsAndJSONSchemaWithTools(t *testing.T) {
	// 1. thinking.budget_tokens maps to agy thought_level tiers when effort is unset.
	cases := []struct {
		budget int
		want   string
	}{
		{2048, "low"},
		{4096, "low"},
		{10000, "medium"},
		{24000, "high"},
		{64000, "xhigh"},
	}
	for _, tc := range cases {
		got := resolveEffort("claude-opus-5-5", messagesRequest{
			Thinking: &thinkingConfig{Type: "enabled", BudgetTokens: tc.budget},
		})
		if got != tc.want {
			t.Errorf("resolveEffort(budget=%d) = %q, want %q", tc.budget, got, tc.want)
		}
	}
	// Explicit output_config.effort still takes precedence over budget_tokens.
	if got := resolveEffort("claude-opus-5-5", messagesRequest{
		OutputConfig: &outputConfig{Effort: "low"},
		Thinking:     &thinkingConfig{Type: "enabled", BudgetTokens: 64000},
	}); got != "low" {
		t.Errorf("explicit effort precedence = %q, want low", got)
	}

	// 2. Unsupported Anthropic server-side tools (type != custom, empty input_schema) are skipped.
	tools, allowed, err := activeTools([]toolDef{
		{Type: "web_search_20250305", Name: "web_search"},
		{Name: "Read", Description: "Read file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}, nil)
	if err != nil || len(tools) != 1 || tools[0].Name != "Read" || allowed["web_search"] {
		t.Fatalf("activeTools server-tool filter failed: tools=%+v allowed=%v err=%v", tools, allowed, err)
	}
	// Server-side-only tool list yields zero active tools.
	onlyServer, _, err := activeTools([]toolDef{{Type: "web_search_20250305", Name: "web_search"}}, nil)
	if err != nil || len(onlyServer) != 0 {
		t.Fatalf("server-only tools = %+v err=%v, want empty", onlyServer, err)
	}

	// 3. json_schema is preserved in baseSys when tools are active.
	s := &Server{}
	pt, err := s.buildMessagesPrompt(messagesRequest{
		Tools: []toolDef{{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		OutputConfig: &outputConfig{
			Format: &outputFormat{
				Type:   "json_schema",
				Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
			},
		},
		Messages: []message{{Role: "user", Content: "check"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pt.baseSys, `{"type":"object","properties":{"ok":{"type":"boolean"}}}`) {
		t.Fatalf("json_schema dropped when tools active: baseSys=%q", pt.baseSys)
	}

	// 4. Script-aware CJK token estimator reflects ~1.3 tokens/CJK rune (vs len/4 undercounting).
	cjk := strings.Repeat("你好世界測試", 20) // 120 CJK runes = 360 UTF-8 bytes
	est := estimateTextTokens(cjk)
	if est < 140 || est > 180 {
		t.Fatalf("CJK token estimate for 120 runes = %d, want in [140, 180]", est)
	}
}

func TestACPAutoReplenishesSpareWarmWorker(t *testing.T) {
	agy, _, startsPath := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir(), MinWarmWorkers: 1}
	t.Cleanup(s.Close)

	s.Prewarm(context.Background())

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
	}

	// Wait briefly for the async spare replenishment to finish and park a 2nd worker.
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.pool.mu.Lock()
		idleN := len(s.pool.idle)
		s.pool.mu.Unlock()
		if idleN >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected pool to replenish a spare warm worker (idle=%d)", idleN)
		}
		time.Sleep(10 * time.Millisecond)
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 2 {
		t.Fatalf("worker starts = %d, want 2 (initial prewarm + 1 replenished spare)", n)
	}
}

func TestACPSessionOwnershipOn429StopSequenceAndConcurrentTurn(t *testing.T) {
	// 1. 429 warning banner on a continued session closes the detached session,
	// evicts it from the store, keeps the warm worker alive, and forces a fresh
	// session on the next turn (never replaying a delta onto a mutated session).
	agy429, log429, starts429 := fullCapACPAgy(t, `
      if [ "$turn_n" = "2" ]; then
        printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n⚠ Quota reached. Try again later.\n"}}}}'
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":0,"outputTokens":0}}}\n' "$id"
        continue
      fi`)
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy429, WorkDir: t.TempDir(), SessionStorePath: storePath, PathLog: &pathBuf}
	t.Cleanup(s.Close)

	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"FIRST_MSG"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	// Turn 2 attempts continuation, receives 429 warning banner.
	b2 := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"FIRST_MSG"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"SECOND_MSG"}]}`
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("turn 2 status=%d, want 429: %s", rec2.Code, rec2.Body.String())
	}
	// Turn 3 retries the same request: must start fresh with full history (not continue/resume).
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d: %s", rec3.Code, rec3.Body.String())
	}
	startsRaw, _ := os.ReadFile(starts429)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("429 on continued session restarted worker (%d starts, want 1)", n)
	}
	logRaw, _ := os.ReadFile(log429)
	if !strings.Contains(string(logRaw), `"method":"session/close"`) {
		t.Fatalf("expected session/close after 429 on continued session:\n%s", logRaw)
	}
	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue\nagy-acp path=fresh" {
		t.Fatalf("path telemetry = %q, want fresh -> continue -> fresh", got)
	}

	// 2. Streaming stop_sequence truncation closes and drops the unrecorded session.
	agyStop, logStop, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "1" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"type":"text","text":"hello STOP world"}}}}\n'
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
        continue
      fi`)
	sStop := &Server{Agy: agyStop, WorkDir: t.TempDir()}
	t.Cleanup(sStop.Close)
	recS := httptest.NewRecorder()
	sStop.Handler().ServeHTTP(recS, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"stop_sequences":["STOP"],"messages":[{"role":"user","content":"go"}]}`)))
	if recS.Code != http.StatusOK || !strings.Contains(recS.Body.String(), `"stop_reason":"stop_sequence"`) {
		t.Fatalf("stop_sequence stream status=%d body=%s", recS.Code, recS.Body.String())
	}
	stopLogRaw, _ := os.ReadFile(logStop)
	if !strings.Contains(string(stopLogRaw), `"method":"session/close"`) {
		t.Fatalf("stop_sequence did not close unrecorded session:\n%s", stopLogRaw)
	}
	if len(sStop.pool.store.entries) != 0 {
		t.Fatalf("stop_sequence leaked session into store: %d entries", len(sStop.pool.store.entries))
	}

	// 3. Concurrent requests sharing a persisted session prefix must never double-resume.
	agyConc, logConc, _ := fullCapACPAgy(t, `
      if [ "$turn_n" != "1" ]; then
        sleep 0.25
      fi`)
	concStore := filepath.Join(t.TempDir(), "conc-sessions.json")
	sSeed := &Server{Agy: agyConc, WorkDir: t.TempDir(), SessionStorePath: concStore}
	recSeed := httptest.NewRecorder()
	sSeed.Handler().ServeHTTP(recSeed, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"SEED"}]}`)))
	if recSeed.Code != http.StatusOK {
		t.Fatalf("seed status=%d: %s", recSeed.Code, recSeed.Body.String())
	}
	sSeed.Close()

	sConc := &Server{Agy: agyConc, WorkDir: t.TempDir(), SessionStorePath: concStore}
	t.Cleanup(sConc.Close)
	bodyConc := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"SEED"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"BRANCH"}]}`
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			sConc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(bodyConc)))
			codes[idx] = rec.Code
		}(i)
	}
	wg.Wait()
	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("concurrent codes = %v, want [200 200]", codes)
	}
	concLog, _ := os.ReadFile(logConc)
	if n := strings.Count(string(concLog), `"method":"session/resume"`); n != 1 {
		t.Fatalf("concurrent session/resume count = %d, want 1 (never double-resume):\n%s", n, concLog)
	}
}

func TestACPTransientResumeAndForkErrorsPreserveStore(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	failFlag := filepath.Join(dir, "fail-once")
	if err := os.WriteFile(failFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TRANSIENT_LOG", logPath)
	t.Setenv("TRANSIENT_FAIL", failFlag)
	script := `sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$TRANSIENT_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s-%s"}}\n' "$id" "$$" "$sess_n"
      ;;
    *'"method":"session/resume"'*)
      if [ -f "$TRANSIENT_FAIL" ]; then
        rm -f "$TRANSIENT_FAIL"
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"temporary upstream timeout"}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      fi
      ;;
    *'"method":"session/close"'*|*'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-1","content":{"type":"text","text":"ok"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done`
	agy := fakeAgy(t, script)
	storePath := filepath.Join(dir, "sessions.json")

	// Seed session S1 in store via Server 1.
	s1 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	rec1 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"U1"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("seed status=%d", rec1.Code)
	}
	s1.Close()

	// Server 2 attempts resume -> transient -32000 error -> falls back to fresh,
	// BUT S1 must remain in store so Server 3 can still resume S1!
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	rec2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"ok"},{"role":"user","content":"U2A"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("s2 status=%d", rec2.Code)
	}
	s2.Close()

	s3 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s3.Close)
	rec3 := httptest.NewRecorder()
	s3.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"ok"},{"role":"user","content":"U2B"}]}`)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("s3 status=%d", rec3.Code)
	}
	logRaw, _ := os.ReadFile(logPath)
	if n := strings.Count(string(logRaw), `"method":"session/resume"`); n != 2 {
		t.Fatalf("session/resume count = %d, want 2 (transient error must preserve store entry):\n%s", n, logRaw)
	}
	if !isACPNotFoundError(&acpRPCError{Code: -32602, Message: "invalid params"}) {
		t.Fatal("expected -32602 to classify as not-found")
	}
	if isACPNotFoundError(&acpRPCError{Code: -32000, Message: "temporary upstream timeout"}) {
		t.Fatal("expected -32000 transient error NOT to classify as not-found")
	}
}

func TestACPBillingHeaderStrippedAndToolChoiceNotBaked(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

	toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	// Turn 1 carries Claude Code's rotating x-anthropic-billing-header AND tool_choice=any.
	b1 := fmt.Sprintf(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.337; cch=aaa11; cc_turn_index=1;"},{"type":"text","text":"STABLE_SYS"}],"tools":%s,"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"U1"}]}`, toolsJSON)
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}

	// Turn 2 rotates cch=bbb22 & cc_turn_index=2 and switches tool_choice back to auto.
	b2 := fmt.Sprintf(`{"model":"claude-opus-5-5","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.337; cch=bbb22; cc_turn_index=2;"},{"type":"text","text":"STABLE_SYS"}],"tools":%s,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U2"}]}`, toolsJSON)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}

	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue" {
		t.Fatalf("path telemetry = %q, want fresh -> continue despite rotating billing header", got)
	}
	logRaw, _ := os.ReadFile(logPath)
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(l, `"method":"session/new"`) {
			if strings.Contains(l, "x-anthropic-billing-header") {
				t.Fatalf("billing header leaked into session/new systemPrompt.append: %s", l)
			}
			if strings.Contains(l, "REQUIRED:") {
				t.Fatalf("per-turn tool_choice REQUIRED leaked into immutable session/new systemPrompt.append: %s", l)
			}
		}
	}
}

func TestACPNonStreamToolUseContinuationAndParallelToolResultAttribution(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "1" ]; then
        tag="$TEST_TOOL_TAG"
        # Emit two parallel tool calls: Read uses "input" with UNSORTED JSON keys
        # (z before a) and Grep uses OpenAI-style "arguments" fallback alias.
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-tools","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"z\\":1,\\"a\\":\\"foo\\"}}</%s><%s>{\\"name\\":\\"Grep\\",\\"arguments\\":{\\"pattern\\":\\"bar\\"}}</%s>"}}}}\n' "$tag" "$tag" "$tag" "$tag"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":20}}}\n' "$id"
        continue
      fi`)
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)
	t.Setenv("TEST_TOOL_TAG", s.toolTag())

	toolsJSON := `[
		{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"z":{"type":"integer"},"a":{"type":"string"}}}},
		{"name":"Grep","description":"Search","input_schema":{"type":"object","properties":{"pattern":{"type":"string"}}}}
	]`
	// Turn 1: non-streaming request that triggers 2 parallel tool_use blocks.
	b1 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"inspect files"}]}`, toolsJSON)
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	var resp1 struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if len(resp1.Content) != 2 {
		t.Fatalf("expected 2 parallel tool_use blocks, got %+v", resp1.Content)
	}
	in1, _ := resp1.Content[0]["input"].(map[string]any)
	in2, _ := resp1.Content[1]["input"].(map[string]any)
	if in1["a"] != "foo" || in1["z"] != float64(1) {
		t.Fatalf("Read tool_use input = %#v, want {a:foo z:1}", in1)
	}
	if in2["pattern"] != "bar" {
		t.Fatalf("Grep arguments alias input = %#v, want {pattern:bar}", in2)
	}
	id1, _ := resp1.Content[0]["id"].(string)
	id2, _ := resp1.Content[1]["id"].(string)

	// Turn 2: echo assistant tool_use blocks back (keys now sorted by Go json decode)
	// plus parallel tool_result blocks and a tool_reference block.
	turn2Req := map[string]any{
		"model": "claude-opus-5-5",
		"tools": json.RawMessage(toolsJSON),
		"messages": []map[string]any{
			{"role": "user", "content": "inspect files"},
			{"role": "assistant", "content": resp1.Content},
			{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": id1, "content": "READ_BODY"},
				{"type": "tool_result", "tool_use_id": id2, "content": "GREP_BODY"},
				{"type": "tool_reference", "tool_name": "Bash"},
			}},
		},
	}
	b2, _ := json.Marshal(turn2Req)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}

	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue" {
		t.Fatalf("non-streaming tool_use continuation missed: paths=%q", got)
	}
	logRaw, _ := os.ReadFile(logPath)
	var promptLines []string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(l, `"method":"session/prompt"`) {
			promptLines = append(promptLines, l)
		}
	}
	if len(promptLines) != 2 {
		t.Fatalf("expected 2 prompts, got %d", len(promptLines))
	}
	delta := promptLines[1]
	for _, want := range []string{
		"[tool result Read tool_use_id=" + id1 + "] READ_BODY",
		"[tool result Grep tool_use_id=" + id2 + "] GREP_BODY",
		"[tool reference Bash]",
	} {
		if !strings.Contains(delta, want) {
			t.Fatalf("delta prompt missing %q:\n%s", want, delta)
		}
	}
}

func TestACPUsageUpdatePreferredAndUnknownServerRPCReturnsMethodNotFound(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	t.Setenv("RPC_TEST_LOG", logPath)
	script := `pending_id=""
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$RPC_TEST_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-rpc-1"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      pending_id="$id"
      # Server sends a non-permission client RPC; adapter must reply with JSON-RPC -32601.
      printf '{"jsonrpc":"2.0","id":77,"method":"fs/read_text_file","params":{"path":"/etc/hosts"}}\n'
      ;;
    *'"id":77'*)
      # Emit authoritative usage_update.used=18500 alongside overlapping inputTokens/cachedReadTokens.
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-rpc-1","update":{"sessionUpdate":"usage_update","used":18500,"size":1000000}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-rpc-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":18000,"outputTokens":500,"cachedReadTokens":12000}}}\n' "$pending_id"
      ;;
  esac
done`
	agy := fakeAgy(t, script)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"ping"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
	}

	// Verify -32601 reply for unknown server RPC fs/read_text_file.
	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), `"id":77`) || !strings.Contains(string(logRaw), `-32601`) {
		t.Fatalf("expected JSON-RPC -32601 error reply for id=77:\n%s", logRaw)
	}

	// Verify calibrated count_tokens prefers usage_update.used (18500) over summed 30500.
	recCT := httptest.NewRecorder()
	s.Handler().ServeHTTP(recCT, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"ping"},{"role":"assistant","content":"done"}]}`)))
	var ctOut struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(recCT.Body.Bytes(), &ctOut); err != nil || ctOut.InputTokens != 18500 {
		t.Fatalf("calibrated count_tokens = %d, want 18500 (body=%s)", ctOut.InputTokens, recCT.Body.String())
	}
}

func TestACPCloseAllRunsInParallel(t *testing.T) {
	// Each fake worker ignores stdin EOF for 350ms before exiting.
	// Closing 2 idle workers in parallel should take ~350ms, well under 650ms.
	script := `while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
  esac
done
sleep 0.35`
	agy := fakeAgy(t, script)
	var pool acpPool
	w1, err := startACPWorker(context.Background(), agy, "")
	if err != nil {
		t.Fatal(err)
	}
	w2, err := startACPWorker(context.Background(), agy, "")
	if err != nil {
		w1.close(true)
		t.Fatal(err)
	}
	pool.release(w1)
	pool.release(w2)

	start := time.Now()
	pool.closeAll()
	if elapsed := time.Since(start); elapsed >= 650*time.Millisecond {
		t.Fatalf("closeAll took %v for 2x350ms workers, expected parallel close (<650ms)", elapsed)
	}
}

func TestACPRestartResumesToolSessionWithPersistedToolTag(t *testing.T) {
	// Turn 2 on Server 2 emits a tool call using Server 1's original XML tag
	// (matching agy's persisted conversation history). Server 2 must reuse that
	// persisted tool_tag across restart and parse it as tool_use.
	agy, _, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "2" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-2","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"path\\":\\"a.go\\"}}</%s>"}}}}\n' "$S1_TAG" "$S1_TAG"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":20,"outputTokens":10}}}\n' "$id"
        continue
      fi`)
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

	s1 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	s1Tag := s1.toolTag()
	t.Setenv("S1_TAG", s1Tag)
	b1 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"start"}]}`, toolsJSON)
	rec1 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("s1 turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	s1.Close()

	var pathBuf bytes.Buffer
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath, PathLog: &pathBuf}
	t.Cleanup(s2.Close)
	if s2.toolTag() == s1Tag {
		t.Fatalf("expected distinct default toolTag on restarted Server")
	}
	b2 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"start"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"read a.go"}]}`, toolsJSON)
	rec2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("s2 turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}
	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=resume" {
		t.Fatalf("restarted tool turn path = %q, want resume", got)
	}
	if !strings.Contains(rec2.Body.String(), `"stop_reason":"tool_use"`) || !strings.Contains(rec2.Body.String(), `"path":"a.go"`) {
		t.Fatalf("restarted server failed to parse resumed tool call with persisted tag: %s", rec2.Body.String())
	}

	// Legacy persisted tool record with missing tool_tag must NOT resume (falls back to fresh).
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var recs []persistedSessionRecord
	if err := json.Unmarshal(raw, &recs); err != nil || len(recs) == 0 {
		t.Fatalf("decode persisted store: err=%v len=%d", err, len(recs))
	}
	recs[0].ToolTag = ""
	stripped, _ := json.Marshal(recs)
	if err := os.WriteFile(storePath, stripped, 0o600); err != nil {
		t.Fatal(err)
	}
	var legacyPaths bytes.Buffer
	s3 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath, PathLog: &legacyPaths}
	t.Cleanup(s3.Close)
	rec3 := httptest.NewRecorder()
	s3.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("s3 legacy status=%d: %s", rec3.Code, rec3.Body.String())
	}
	if got := strings.TrimSpace(legacyPaths.String()); got != "agy-acp path=fresh" {
		t.Fatalf("legacy tool record without tool_tag used %q, want fresh", got)
	}
}

func TestACPCloseSessionHonorsContextCancellation(t *testing.T) {
	// Fake ACP server that hangs indefinitely on session/close.
	script := `while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      sleep 30
      ;;
  esac
done`
	agy := fakeAgy(t, script)
	w, err := startACPWorker(context.Background(), agy, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.close(true)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	w.closeSession(ctx, "sid-stuck")
	if elapsed := time.Since(start); elapsed >= 1500*time.Millisecond {
		t.Fatalf("closeSession blocked for %v after ctx cancellation, want quick abort", elapsed)
	}
}

func TestACPEffortRevertToDefaultStartsFresh(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, "")
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath, PathLog: &pathBuf}
	t.Cleanup(s.Close)

	// Turn 1 sets explicit effort=none via thinking.type=disabled.
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"U1"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	// Turn 2 reverts to default (unspecified effort=""): must NOT continue stuck on none.
	b2 := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U2"}]}`
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}
	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=fresh" {
		t.Fatalf("reverting effort none->default paths = %q, want fresh -> fresh", got)
	}
}

func TestACPWarmingPoolWaiterCancelAndNoTripleSpawn(t *testing.T) {
	dir := t.TempDir()
	startsPath := filepath.Join(dir, "starts.log")
	t.Setenv("WARM_STARTS", startsPath)
	script := `printf '%s\n' "$$" >> "$WARM_STARTS"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sleep 0.35
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$$"
      ;;
  esac
done`
	agy := fakeAgy(t, script)

	// 1. Waiter cancels during prewarm -> next acquire must still claim the booting worker (1 total start).
	var p1 acpPool
	defer p1.closeAll()
	go p1.prewarm(context.Background(), agy, "")
	deadline := time.Now().Add(2 * time.Second)
	for {
		p1.mu.Lock()
		w := p1.warming != nil
		p1.mu.Unlock()
		if w {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prewarm never entered warming state")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := p1.acquire(cancelCtx, agy, "", true, nil); err == nil {
		t.Fatal("expected cancelled waiter to fail")
	}
	w, reused, err := p1.acquire(context.Background(), agy, "", true, nil)
	if err != nil || !reused || w == nil {
		t.Fatalf("second acquire after waiter cancel = (reused=%v, err=%v), want reused prewarmed worker", reused, err)
	}
	p1.release(w)
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("worker starts after waiter cancel = %d, want 1", n)
	}

	// 2. Two concurrent acquires during prewarm with minWarm=1 must spawn at most 2 workers (never 3).
	starts2 := filepath.Join(dir, "starts2.log")
	t.Setenv("WARM_STARTS", starts2)
	var p2 acpPool
	p2.setMinWarm(1)
	defer p2.closeAll()
	go p2.prewarm(context.Background(), agy, "")
	deadline = time.Now().Add(2 * time.Second)
	for {
		p2.mu.Lock()
		warming := p2.warming != nil
		p2.mu.Unlock()
		if warming {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("p2 prewarm never entered warming state")
		}
		time.Sleep(5 * time.Millisecond)
	}
	var wg sync.WaitGroup
	workers := make([]*acpWorker, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wk, _, err := p2.acquire(context.Background(), agy, "", true, nil)
			if err != nil {
				t.Errorf("acquire[%d] err: %v", idx, err)
				return
			}
			workers[idx] = wk
		}(i)
		time.Sleep(25 * time.Millisecond)
	}
	wg.Wait()
	for _, wk := range workers {
		if wk != nil {
			p2.release(wk)
		}
	}
	raw2, _ := os.ReadFile(starts2)
	if n := len(strings.Split(strings.TrimSpace(string(raw2)), "\n")); n > 2 {
		t.Fatalf("concurrent acquires during prewarm spawned %d workers, want <= 2", n)
	}
}

func TestACPForcedToolChoicePreservesContinuation(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

	toolsJSON := `[
		{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
		{"name":"Grep","description":"Search","input_schema":{"type":"object","properties":{"q":{"type":"string"}}}}
	]`
	// Turn 1: auto
	b1 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"U1"}]}`, toolsJSON)
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	// Turn 2: forced single tool_choice=Read -> must still continue warm session!
	b2 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"tool_choice":{"type":"tool","name":"Read"},"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U2"}]}`, toolsJSON)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}
	// Turn 3: back to auto -> must still continue!
	b3 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U2"},{"role":"assistant","content":"reply-2"},{"role":"user","content":"U3"}]}`, toolsJSON)
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b3)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 status=%d: %s", rec3.Code, rec3.Body.String())
	}
	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue\nagy-acp path=continue" {
		t.Fatalf("forced tool_choice paths = %q, want fresh -> continue -> continue", got)
	}
	logRaw, _ := os.ReadFile(logPath)
	if n := strings.Count(string(logRaw), `"method":"session/new"`); n != 1 {
		t.Fatalf("session/new count = %d, want 1", n)
	}
}

func TestACPTruncatedStreamToolTagEmitsProseNotToolUse(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "1" ]; then
        tag="$TRUNC_TAG"
        # Truncated JSON inside tool_use input (never closes brace or tag).
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-trunc","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"path\\":\\"half"}}}}\n' "$tag"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
        continue
      fi`)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)
	t.Setenv("TRUNC_TAG", s.toolTag())

	toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","stream":true,"tools":%s,"messages":[{"role":"user","content":"go"}]}`, toolsJSON))))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
	}
	sse := rec.Body.String()
	if strings.Contains(sse, `"type":"tool_use"`) {
		t.Fatalf("truncated <tag> must not emit a broken tool_use block:\n%s", sse)
	}
	if !strings.Contains(sse, `"stop_reason":"end_turn"`) {
		t.Fatalf("expected stop_reason end_turn for unclosed <tag>:\n%s", sse)
	}
}

func TestACPCloseSessionRepeatedDoesNotKillHealthyWorker(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, "")
	w, err := startACPWorker(context.Background(), agy, t.TempDir())
	if err != nil {
		t.Fatalf("startACPWorker: %v", err)
	}
	defer w.close(true)

	// 20 consecutive healthy closeSession calls would hit the old
	// watchContext select race with probability 1 - 0.5^20 (~99.9999%).
	for i := 0; i < 20; i++ {
		w.closeSession(context.Background(), fmt.Sprintf("sid-%d", i))
		if !w.alive() || w.cancelAt.Load() != 0 {
			t.Fatalf("healthy worker killed on closeSession #%d (alive=%v cancelAt=%d)", i+1, w.alive(), w.cancelAt.Load())
		}
	}

	// Once signalTerm marks cancelAt, alive() must immediately report false
	// even before cmd.Wait closes waitDone so release() never pools a dying worker.
	w.cancelAt.Store(1)
	if w.alive() {
		t.Fatalf("alive() returned true after cancelAt was set")
	}
	w.cancelAt.Store(0)
}

func TestACPMaybeReplenishTracksMultipleReplenishesWithoutLifecycle(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, "")
	var p acpPool
	p.setMinWarm(1)
	workDir := t.TempDir()

	// Trigger two replenishes without calling setLifecycle.
	for round := 1; round <= 2; round++ {
		p.maybeReplenish(agy, workDir)
		p.mu.Lock()
		done := p.warming
		bg := p.lifeBG
		p.mu.Unlock()
		if bg != &p.replenishWG {
			t.Fatalf("round %d: lifeBG=%p, want &p.replenishWG (%p)", round, bg, &p.replenishWG)
		}
		if done != nil {
			<-done
		}
		w, reused, err := p.acquire(context.Background(), agy, workDir, true, nil)
		if err != nil || !reused {
			t.Fatalf("round %d: acquire reused=%v err=%v", round, reused, err)
		}
		w.close(true)
	}
	p.closeAll()
}

func TestACPStartChecksCancelledCtxAndResumeAbortsOnWorkerGone(t *testing.T) {
	// startACPWorker must reject an already-cancelled ctx without invoking agy.
	marker := filepath.Join(t.TempDir(), "invoked")
	agy := fakeAgy(t, `touch "`+marker+`"`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := startACPWorker(ctx, agy, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("startACPWorker(cancelled) err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("startACPWorker invoked agy despite already-cancelled ctx")
	}

	// prepareSession path 3 (session/resume) must return errACPWorkerGone
	// immediately instead of falling through to readySessionID when the worker dies.
	dieOnResume := fakeAgy(t, `while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/resume"'*)
      exit 0
      ;;
  esac
done`)
	w, err := startACPWorker(context.Background(), dieOnResume, t.TempDir())
	if err != nil {
		t.Fatalf("startACPWorker: %v", err)
	}
	defer w.close(true)
	w.readySessionID = "stale-ready"
	w.readyCWD = "."

	var store acpSessionStore
	fp := acpSessionFingerprint("m", "", "")
	h1 := messageDigest(message{Role: "user", Content: "u1"})
	h2 := messageDigest(message{Role: "assistant", Content: "a1"})
	h3 := messageDigest(message{Role: "user", Content: "u2"})
	store.upsert(&acpSession{
		sessionID: "saved-sid",
		cfg:       sessionConfig{fingerprint: fp},
		msgHashes: [][32]byte{h1, h2},
	})
	in := acpTurnInput{
		opts:      agyOpts{model: "m"},
		cfg:       sessionConfig{fingerprint: fp},
		msgHashes: [][32]byte{h1, h2, h3},
		messages: []message{
			{Role: "user", Content: "u1"},
			{Role: "assistant", Content: "a1"},
			{Role: "user", Content: "u2"},
		},
	}
	if _, err := w.prepareSession(context.Background(), in, &store, "."); !errors.Is(err, errACPWorkerGone) {
		t.Fatalf("prepareSession err = %v, want errACPWorkerGone", err)
	}
	if len(store.entries) != 1 || store.entries[0].sessionID != "saved-sid" {
		t.Fatalf("saved-sid should have been restored to store on worker death, got %d entries", len(store.entries))
	}
}

// TestMessagesRequestFieldsClassifiedForSessionCompat fails whenever a new
// field is added to messagesRequest without explicitly deciding whether it
// belongs in sessionConfig's invariant fingerprint, reconfigurable options,
// monotonic tool contract, or per-turn-only state.
func TestMessagesRequestFieldsClassifiedForSessionCompat(t *testing.T) {
	classified := map[string]string{
		"Model":         "invariant",
		"System":        "invariant",
		"OutputConfig":  "invariant+reconfigurable",
		"Tools":         "monotonic-tools",
		"ToolChoice":    "monotonic-tools+per-turn",
		"Thinking":      "reconfigurable+per-turn",
		"Messages":      "per-turn-prefix-hashed",
		"StopSequences": "per-turn",
		"MaxTokens":     "per-turn",
		"Stream":        "per-turn",
	}
	rt := reflect.TypeOf(messagesRequest{})
	seen := make(map[string]bool, rt.NumField())
	for i := range rt.NumField() {
		name := rt.Field(i).Name
		seen[name] = true
		if _, ok := classified[name]; !ok {
			t.Errorf("messagesRequest.%s is not classified for ACP sessionConfig compatibility", name)
		}
	}
	for name := range classified {
		if !seen[name] {
			t.Errorf("stale classification entry %q: field no longer exists on messagesRequest", name)
		}
	}
}

// TestSessionStoreLeaseSingleOwnerUnderConcurrency hammers acpSessionStore with
// concurrent claim/Commit/Abort/fork callers backed by a real disk file and
// asserts that no sessionID is ever concurrently held by two continue leases.
func TestSessionStoreLeaseSingleOwnerUnderConcurrency(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	var store acpSessionStore
	store.setPath(storePath)

	fp := acpSessionFingerprint("m", "", "")
	h1 := messageDigest(message{Role: "user", Content: "u1"})
	h2 := messageDigest(message{Role: "assistant", Content: "a1"})
	h3 := messageDigest(message{Role: "user", Content: "u2"})
	h4 := messageDigest(message{Role: "assistant", Content: "a2"})
	h5 := messageDigest(message{Role: "user", Content: "u3"})

	for i := range 4 {
		store.upsert(&acpSession{
			sessionID:  fmt.Sprintf("sid-%d", i),
			cfg:        sessionConfig{fingerprint: fp},
			msgHashes:  [][32]byte{h1, h2},
			turnMsgIDs: map[int]string{1: fmt.Sprintf("msg-%d", i)},
		})
	}

	var (
		activeMu sync.Mutex
		active   = make(map[string]int)
		overlap  atomic.Bool
		wg       sync.WaitGroup
	)
	qCont := sessionMatchQuery{
		cfg:       sessionConfig{fingerprint: fp},
		msgHashes: [][32]byte{h1, h2, h3},
	}
	qFork := sessionMatchQuery{
		cfg:       sessionConfig{fingerprint: fp},
		msgHashes: [][32]byte{h1, h2, h5},
	}
	for g := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for iter := range 30 {
				q := qCont
				if (id+iter)%5 == 0 {
					q = qFork
				}
				lease := store.claim(q, true, true, fmt.Sprintf("sid-%d", id%4))
				if lease.kind == leaseContinue {
					sid := lease.session.sessionID
					activeMu.Lock()
					active[sid]++
					if active[sid] > 1 {
						overlap.Store(true)
					}
					activeMu.Unlock()

					time.Sleep(time.Millisecond)

					activeMu.Lock()
					active[sid]--
					activeMu.Unlock()

					switch iter % 3 {
					case 0:
						lease.Abort(false) // transient failure: restore untouched
					case 1:
						updated := lease.session.clone()
						updated.msgHashes = [][32]byte{h1, h2} // keep claimable for next iter
						updated.updatedAt = time.Now().Unix()
						lease.Commit(updated)
					case 2:
						// Mutated failure followed by fresh commit under new sid.
						lease.Abort(true)
						store.upsert(&acpSession{
							sessionID:  fmt.Sprintf("sid-new-%d-%d", id, iter),
							cfg:        sessionConfig{fingerprint: fp},
							msgHashes:  [][32]byte{h1, h2},
							turnMsgIDs: map[int]string{1: "m-new"},
						})
					}
					// Double-settle must be an idempotent no-op.
					lease.Abort(true)
					lease.Commit(&acpSession{sessionID: "bogus", cfg: sessionConfig{fingerprint: fp}, msgHashes: [][32]byte{h1, h2, h3, h4}})
				} else {
					lease.Abort(false)
				}
			}
		}(g)
	}
	wg.Wait()
	if overlap.Load() {
		t.Fatal("two goroutines concurrently held a continue lease on the same sessionID")
	}
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read persisted store: %v", err)
	}
	var recs []persistedSessionRecord
	if err := json.Unmarshal(raw, &recs); err != nil {
		t.Fatalf("persisted store JSON corrupt: %v", err)
	}
	for _, r := range recs {
		if r.SessionID == "bogus" {
			t.Fatal("settled lease allowed a second Commit")
		}
	}
}
