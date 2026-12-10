package agyadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
	if !strings.Contains(argvStr, "--cli_dir_name ") || !strings.Contains(argvStr, "--include-default-customizations=false") {
		t.Fatalf("acp argv = %q, want --cli_dir_name and --include-default-customizations=false", argvStr)
	}
	settingsRaw, err := os.ReadFile(filepath.Join(workDir, "acp-cli", "settings.json"))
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
		claimed := s.pool.warming == nil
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

// TestACPReuseNeverCarriesAClearedEffort pins that any effort transition on an
// otherwise-identical prefix never sends a bare delta prompt to a session agy
// still holds at the previous turn's thought level: between turn 1's and turn
// 2's prompts the fake-agy log must show a fresh session/new (effort joins the
// session fingerprint, so a cleared or changed effort cannot prefix-match a
// held session) or an explicit session/set_config_option at the new level.
func TestACPReuseNeverCarriesAClearedEffort(t *testing.T) {
	for _, tc := range []struct {
		name        string
		turn1Effort string // "" omits output_config: agy's default thought level
		turn2Effort string
	}{
		{"cleared", "high", ""},
		{"changed", "high", "low"},
		{"clearedToHigh", "", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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

			effortCfg := func(effort string) string {
				if effort == "" {
					return ""
				}
				return fmt.Sprintf(`"output_config":{"effort":%q},`, effort)
			}
			toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

			// Turn 1: a streamed tool_use loop on the requested thought level.
			turn1Body := fmt.Sprintf(`{"model":"claude-opus-5-5",%s"system":"UNIQUE_SYS_MARKER","tools":%s,"stream":true,"messages":[{"role":"user","content":"UNIQUE_CE_U1"}]}`, effortCfg(tc.turn1Effort), toolsJSON)
			rec1 := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(turn1Body)))
			if rec1.Code != http.StatusOK {
				t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
			}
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

			// Turn 2: exact continuation on the same prefix, effort transitioned.
			turn2Body := fmt.Sprintf(`{
		"model":"claude-opus-5-5",
		%s"system":"UNIQUE_SYS_MARKER",
		"tools":%s,
		"stream":true,
		"messages":[
			{"role":"user","content":"UNIQUE_CE_U1"},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"internal","signature":"agy-thought"},
				{"type":"tool_use","id":%q,"name":"Read","input":{"path":"/etc/hosts"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":%q,"content":"127.0.0.1 localhost"}
			]}
		]
	}`, effortCfg(tc.turn2Effort), toolsJSON, toolID, toolID)
			rec2 := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(turn2Body)))
			if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "localhost found") {
				t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
			}

			rawLog, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var sessionNews, setConfigs int
			promptsSeen := 0
			freshSetupBetween := false
			for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
				isPrompt := strings.Contains(line, `"method":"session/prompt"`)
				if isPrompt {
					promptsSeen++
				}
				if strings.Contains(line, `"method":"session/new"`) {
					sessionNews++
				}
				if strings.Contains(line, `"method":"session/set_config_option"`) {
					setConfigs++
				}
				if promptsSeen == 1 && !isPrompt &&
					(strings.Contains(line, `"method":"session/new"`) || strings.Contains(line, `"method":"session/set_config_option"`)) {
					freshSetupBetween = true
				}
			}
			if promptsSeen != 2 {
				t.Fatalf("session/prompt count = %d, want 2:\n%s", promptsSeen, rawLog)
			}
			if !freshSetupBetween {
				t.Fatalf("turn 2 at effort %q ran on the held ACP session still at effort %q: no session/new or session/set_config_option between turn 1's and turn 2's prompts (sessionNews=%d setConfigs=%d):\n%s", tc.turn2Effort, tc.turn1Effort, sessionNews, setConfigs, rawLog)
			}
		})
	}
}
