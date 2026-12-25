package agyadapter

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/akleizor/ccmorph/util"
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
pending_sid=""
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
      pending_sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      # Ask the client for permission to run a built-in tool; the adapter must select reject_once.
      printf '%s\n' '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"tool":"run_command","options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"deny","kind":"reject_once"}]}}'
      ;;
    *'"id":99'*)
      # Once permission denial arrives, stream thought + answer and finish the prompt.
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Checking "}}}}\n' "$pending_sid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"pixels."}}}}\n' "$pending_sid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Red "}}}}\n' "$pending_sid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"swatch"}}}}\n' "$pending_sid"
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
	for _, want := range []string{`"text":"Red "`, `"text":"swatch"`, `"cache_read_input_tokens":80`, `"input_tokens":0`, `"output_tokens":17`} {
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
		strings.NewReader(`{"model":"claude-sonnet-5-5","thinking":{"type":"enabled","budget_tokens":8192},"stream":true,"messages":[{"role":"user","content":"first"}]}`)))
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
		strings.NewReader(`{"model":"claude-sonnet-5-5","thinking":{"type":"enabled","budget_tokens":8192},"messages":[{"role":"user","content":"second"}]}`)))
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
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	wantGeminiDir := filepath.Join(homeDir, ".gemini", acpIsolatedGeminiDirName)
	if !strings.Contains(argvStr, "--gemini-dir "+wantGeminiDir) ||
		!strings.Contains(argvStr, "--cli_dir_name ccmorph-strict") ||
		!strings.Contains(argvStr, "--include-default-customizations=false") {
		t.Fatalf("acp argv = %q, want --gemini-dir %s, --cli_dir_name ccmorph-strict and --include-default-customizations=false", argvStr, wantGeminiDir)
	}
	settingsRaw, err := os.ReadFile(filepath.Join(wantGeminiDir, "antigravity-cli", acpStrictCLIDirName, "settings.json"))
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
	prompt, media := renderTestPrompt("", []message{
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
			name:      "real_reply_multi_chunk_with_usage",
			chunks:    []string{"⚠ Note: ", "proceed"},
			result:    `{"stopReason":"end_turn","usage":{"inputTokens":12,"outputTokens":5}}`,
			stream:    true,
			wantCode:  http.StatusOK,
			wantTexts: []string{"⚠ Note: ", "proceed"},
		},
		{
			name:      "unrecognized_multi_chunk_zero_output_banner",
			chunks:    []string{"⚠ ", "upstream ", "hiccup"},
			result:    `{"stopReason":"end_turn"}`,
			stream:    true,
			wantCode:  http.StatusBadGateway,
			wantTexts: []string{`"type":"api_error"`, "upstream hiccup"},
		},
		{
			name:      "multiline_zero_output_banner",
			chunks:    []string{"\n⚠ Quota exceeded on this account.\n", "Line 2 details.\n", "Line 3 reset info.\n"},
			result:    `{"stopReason":"end_turn","usage":{"inputTokens":50,"outputTokens":0}}`,
			stream:    true,
			wantCode:  http.StatusTooManyRequests,
			wantTexts: []string{`"type":"rate_limit_error"`, "Quota exceeded on this account", "Line 3 reset info"},
		},
		{
			name:      "five_line_warning_prefixed_prose_flushes_as_text",
			chunks:    []string{"⚠ line 1\nline 2\nline 3\nline 4\nline 5\n"},
			result:    `{"stopReason":"end_turn"}`,
			stream:    true,
			wantCode:  http.StatusOK,
			wantTexts: []string{"⚠ line 1", "line 5"},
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

func TestPrewarmReusesWarmProcessOnFirstTurn(t *testing.T) {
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
		t.Fatalf("agy starts = %d, want 1 (prewarmed process must be reused)", starts)
	}
	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(logRaw), `"method":"initialize"`); n != 1 {
		t.Fatalf("initialize count = %d, want 1 (prewarmed process reused on first turn)", n)
	}
}

// prewarmMidFlightScriptTemplate waits for AGY_TEST_PREWARM_GATE to answer session/new,
// but exits when stdin closes (the test process ended) or after the scripted
// number of bounded gate polls, so a killed test cannot leave it spinning
// forever. The poll count is compiled into the script instead of read from the
// environment so no caller env can shorten it.
const prewarmMidFlightScriptTemplate = `printf '%s\n' "$$" >> "$AGY_TEST_PREWARM_STARTS"
exec 3<&0
queue="$AGY_TEST_PREWARM_ENTERED.queue"
closed="$AGY_TEST_PREWARM_ENTERED.closed"
: > "$queue"
while :; do
  if [ -s "$queue" ]; then
    line=$(sed -n '1p' "$queue")
    sed '1d' "$queue" > "$queue.next" && mv "$queue.next" "$queue"
  else
    IFS= read -r line || break
  fi
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      : > "$AGY_TEST_PREWARM_ENTERED"
      rm -f "$closed"
      ( while IFS= read -r queued <&3; do printf '%s\n' "$queued" >> "$queue"; done; : > "$closed" ) &
      watcher=$!
      i=0
      tries=__PREWARM_GATE_TRIES__
      while [ ! -f "$AGY_TEST_PREWARM_GATE" ] && [ ! -f "$closed" ] && [ "$i" -lt "$tries" ]; do
        i=$((i + 1))
        sleep 0.1
      done
      kill "$watcher" 2>/dev/null
      wait "$watcher" 2>/dev/null
      if [ -f "$closed" ] || [ ! -f "$AGY_TEST_PREWARM_GATE" ]; then
        exit 0
      fi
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

func prewarmMidFlightScript(tries int) string {
	return strings.Replace(prewarmMidFlightScriptTemplate, "__PREWARM_GATE_TRIES__", strconv.Itoa(tries), 1)
}

// startedAgyLogGroups returns the process group ids recorded in startsPath.
func startedAgyLogGroups(startsPath string) []int {
	raw, err := os.ReadFile(startsPath)
	if err != nil {
		return nil
	}
	var groups []int
	for _, field := range strings.Fields(string(raw)) {
		pid, err := strconv.Atoi(field)
		if err == nil && pid > 0 {
			groups = append(groups, pid)
		}
	}
	return groups
}

// aliveAgyGroups returns the fake agy process groups still alive, known from
// the adapter's start hook and the starts.log pid, without reading the process
// table.
func aliveAgyGroups(startsPath string, tracked int) []int {
	candidates := append(startedAgyLogGroups(startsPath), tracked)
	seen := map[int]bool{}
	own := syscall.Getpgrp()
	for _, pgid := range candidates {
		if pgid <= 0 || pgid == own {
			continue
		}
		if err := syscall.Kill(-pgid, 0); err == nil || errors.Is(err, syscall.EPERM) {
			seen[pgid] = true
		}
	}
	groups := make([]int, 0, len(seen))
	for pgid := range seen {
		groups = append(groups, pgid)
	}
	return groups
}

const (
	// prewarmInterruptHookWait is how long an interrupted prewarm test waits
	// for the adapter's start hook to deliver the fake agy process group id if
	// the signal beat the child's own writes.
	prewarmInterruptHookWait = 2 * time.Second
	// prewarmReapKillWait bounds how long one SIGKILLed fake agy process group
	// may take to disappear while a test reaps it.
	prewarmReapKillWait = 5 * time.Second
	// prewarmInterruptReapBudget is reapStartedAgyOnInterrupt's worst case: the
	// hook wait plus one shared kill deadline across every group it finds.
	prewarmInterruptReapBudget = prewarmInterruptHookWait + prewarmReapKillWait
	// prewarmChildExitWait bounds how long TestKilledPrewarmMidFlightLeavesNoAgyChild
	// waits for its interrupted child binary to run its interrupt cleanup and
	// exit. It exceeds both the 7s reap budget above and the 12s worst case of
	// two independent kill waits plus the hook wait, so a slow cleanup fails on
	// its own assertion instead of a premature parent timeout.
	prewarmChildExitWait = 20 * time.Second
)

func killProcessGroupAndWait(pgid int) {
	killProcessGroupAndWaitUntil(pgid, time.Now().Add(prewarmReapKillWait))
}

// killProcessGroupAndWaitUntil SIGKILLs pgid's process group and waits for it
// to disappear, giving up at deadline.
func killProcessGroupAndWaitUntil(pgid int, deadline time.Time) {
	if pgid <= 0 || pgid == syscall.Getpgrp() {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	for {
		if err := syscall.Kill(-pgid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// killStartedAgyGroup SIGKILLs and waits every fake agy process group known
// from the adapter start hook or startsPath, so a failed or interrupted test
// cannot leave one behind.
func killStartedAgyGroup(startsPath string, tracked int) {
	for _, pgid := range aliveAgyGroups(startsPath, tracked) {
		killProcessGroupAndWait(pgid)
	}
}

// reapStartedAgyOnInterrupt waits briefly for the adapter's start hook to
// deliver the process group id if the interrupt beat the child's own writes,
// then kills and waits every live group within one shared kill deadline so a
// group that stays visible to kill(0) cannot double the wait.
func reapStartedAgyOnInterrupt(startsPath string, tracked *atomic.Int64) {
	hookDeadline := time.Now().Add(prewarmInterruptHookWait)
	for {
		groups := aliveAgyGroups(startsPath, int(tracked.Load()))
		if len(groups) > 0 {
			killDeadline := time.Now().Add(prewarmReapKillWait)
			for _, pgid := range groups {
				killProcessGroupAndWaitUntil(pgid, killDeadline)
			}
			for _, pgid := range aliveAgyGroups(startsPath, int(tracked.Load())) {
				killProcessGroupAndWaitUntil(pgid, killDeadline)
			}
			return
		}
		if !time.Now().Before(hookDeadline) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cleanupStartedAgyOnInterrupt kills and waits the fake agy process group if
// the test binary is interrupted (SIGINT/SIGTERM/SIGHUP), since t.Cleanup does
// not run on those signals.
func cleanupStartedAgyOnInterrupt(t *testing.T, startsPath string, tracked *atomic.Int64) {
	t.Helper()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	done := make(chan struct{})
	t.Cleanup(func() {
		signal.Stop(sigs)
		close(done)
	})
	go func() {
		select {
		case sig := <-sigs:
			reapStartedAgyOnInterrupt(startsPath, tracked)
			os.Exit(128 + int(sig.(syscall.Signal)))
		case <-done:
		}
	}()
}

// TestPrewarmMidFlightFakeAgyExitsOnClosedStdinOrBoundedGate pins the two
// self-termination paths of the fake agy used by the prewarm cancellation test:
// stdin closing while gated and reaching the bounded gate wait.
func TestPrewarmMidFlightFakeAgyExitsOnClosedStdinOrBoundedGate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		closeStdin bool
		tries      int
	}{
		{name: "stdin-closes", closeStdin: true, tries: 100},
		{name: "gate-wait-bounded", closeStdin: false, tries: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			entered := filepath.Join(dir, "entered")
			gate := filepath.Join(dir, "gate")
			startsPath := filepath.Join(dir, "starts.log")
			t.Setenv("AGY_TEST_PREWARM_ENTERED", entered)
			t.Setenv("AGY_TEST_PREWARM_GATE", gate)
			t.Setenv("AGY_TEST_PREWARM_STARTS", startsPath)
			cmd := exec.Command(fakeAgy(t, prewarmMidFlightScript(tc.tries)), "acp", "--stdio")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Stdout = new(bytes.Buffer)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitDone := make(chan error, 1)
			go func() { waitDone <- cmd.Wait() }()
			exited := false
			t.Cleanup(func() {
				if exited {
					return
				}
				_ = stdin.Close()
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-waitDone
			})
			if _, err := fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{}}`); err != nil {
				t.Fatal(err)
			}
			waitForFile(t, entered)
			if tc.closeStdin {
				if err := stdin.Close(); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-waitDone:
				exited = true
				if err != nil {
					t.Fatalf("fake agy exited with %v, want 0", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("fake agy did not exit after its stdin closed or its bounded gate wait")
			}
		})
	}
}

// prewarmKilledHelperArgv0 marks a child test binary launched by
// startPrewarmChild as the parked helper process for
// TestKilledPrewarmMidFlightLeavesNoAgyChild. The launcher sets argv[0]
// explicitly, so no inherited environment variable can turn the standalone
// cancellation test into the parked helper.
const prewarmKilledHelperArgv0 = "ccmorph-prewarm-killed-helper"

// prewarmMidFlightHarness is the gated fake-agy prewarm shared by the
// mid-flight cancellation test and its killed-helper child process.
type prewarmMidFlightHarness struct {
	dir         string
	entered     string
	gate        string
	startsPath  string
	hookPath    string
	tracked     atomic.Int64
	server      *Server
	prewarmDone chan struct{}
}

func startPrewarmMidFlight(t *testing.T) *prewarmMidFlightHarness {
	t.Helper()
	dir := t.TempDir()
	h := &prewarmMidFlightHarness{
		dir:         dir,
		entered:     filepath.Join(dir, "entered"),
		gate:        filepath.Join(dir, "gate"),
		startsPath:  filepath.Join(dir, "starts.log"),
		hookPath:    filepath.Join(dir, "hookpid"),
		prewarmDone: make(chan struct{}),
	}
	t.Setenv("AGY_TEST_PREWARM_ENTERED", h.entered)
	t.Setenv("AGY_TEST_PREWARM_GATE", h.gate)
	t.Setenv("AGY_TEST_PREWARM_STARTS", h.startsPath)

	restoreHook := observeACPStart(func(pgid int) {
		h.tracked.Store(int64(pgid))
		_ = os.WriteFile(h.hookPath, []byte(strconv.Itoa(pgid)), 0o600)
	})
	t.Cleanup(restoreHook)
	agy := fakeAgy(t, prewarmMidFlightScript(100))
	cleanupStartedAgyOnInterrupt(t, h.startsPath, &h.tracked)
	t.Cleanup(func() { killStartedAgyGroup(h.startsPath, int(h.tracked.Load())) })
	h.server = &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(h.server.Close)

	go func() {
		defer close(h.prewarmDone)
		h.server.Prewarm(context.Background())
	}()
	return h
}

// waitEntered waits until Prewarm has entered session/new.
func (h *prewarmMidFlightHarness) waitEntered(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(h.entered); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("prewarm never reached session/new")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// testPrewarmKilledMidFlightHelper is the helper half of
// TestKilledPrewarmMidFlightLeavesNoAgyChild. It writes ready only after the
// fake agy has recorded its pid and reached session/new, handing ownership of
// startsPath to the parent test, then parks without reading startsPath or
// running t.Cleanup until the parent kills or interrupts it.
func testPrewarmKilledMidFlightHelper(t *testing.T, h *prewarmMidFlightHarness) {
	if err := os.WriteFile(filepath.Join(h.dir, "ready"), []byte("ready"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-time.After(prewarmChildExitWait + 10*time.Second):
		t.Fatal("parent never signaled the parked prewarm helper")
	}
}

// prewarmChild owns one child test binary running the gated prewarm in helper
// mode, its captured output and its cleanup.
type prewarmChild struct {
	t          *testing.T
	cmd        *exec.Cmd
	scratch    string
	output     bytes.Buffer
	waitDone   chan error
	exited     bool
	startsPath string
	agyPID     int
}

func startPrewarmChild(t *testing.T) *prewarmChild {
	t.Helper()
	scratch := t.TempDir()
	c := &prewarmChild{t: t, scratch: scratch, waitDone: make(chan error, 1)}
	c.cmd = exec.Command(os.Args[0], "-test.run=^TestPrewarmMidFlightAttachesAndHandlesCancellation$", "-test.count=1")
	c.cmd.Args[0] = prewarmKilledHelperArgv0
	c.cmd.Env = append(os.Environ(), "TMPDIR="+scratch)
	c.cmd.Stdout = &c.output
	c.cmd.Stderr = &c.output
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { c.waitDone <- c.cmd.Wait() }()
	t.Cleanup(c.cleanup)
	return c
}

func (c *prewarmChild) cleanup() {
	if !c.exited {
		_ = c.cmd.Process.Kill()
		<-c.waitDone
		c.exited = true
	}
	if c.agyPID > 0 {
		killProcessGroupAndWait(c.agyPID)
	}
	if c.startsPath != "" {
		killStartedAgyGroup(c.startsPath, c.agyPID)
	}
}

// pollExit reports the child's exit error if it has already exited.
func (c *prewarmChild) pollExit() (error, bool) {
	select {
	case err := <-c.waitDone:
		c.exited = true
		return err, true
	default:
		return nil, false
	}
}

// waitPID waits for a scratch file named marker to hold a positive pid as its
// first field, returning the pid and path, and fails if the child exits first.
func (c *prewarmChild) waitPID(marker string, deadline time.Time) (int, string) {
	c.t.Helper()
	for {
		var markPath string
		_ = filepath.Walk(c.scratch, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && info.Name() == marker && markPath == "" {
				markPath = path
			}
			return nil
		})
		if markPath != "" {
			if raw, err := os.ReadFile(markPath); err == nil {
				fields := strings.Fields(string(raw))
				if len(fields) > 0 {
					if p, err := strconv.Atoi(fields[0]); err == nil && p > 0 {
						return p, markPath
					}
				}
			}
		}
		if err, ok := c.pollExit(); ok {
			c.t.Fatalf("prewarm test exited before writing %s: %v\n%s", marker, err, c.output.String())
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("prewarm test never wrote %s", marker)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitFile waits for a scratch file named name to appear, returning its path,
// and fails if the child exits first. It marks the explicit handoff point: once
// ready exists the parent owns startsPath.
func (c *prewarmChild) waitFile(name string, deadline time.Time) string {
	c.t.Helper()
	for {
		var found string
		_ = filepath.Walk(c.scratch, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && info.Name() == name && found == "" {
				found = path
			}
			return nil
		})
		if found != "" {
			return found
		}
		if err, ok := c.pollExit(); ok {
			c.t.Fatalf("prewarm test exited before handing off ownership (%s): %v\n%s", name, err, c.output.String())
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("prewarm test never handed off ownership (%s)", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitExit waits up to timeout for the child to exit, returning its error or
// failing with what.
func (c *prewarmChild) waitExit(timeout time.Duration, what string) error {
	c.t.Helper()
	select {
	case err := <-c.waitDone:
		c.exited = true
		return err
	case <-time.After(timeout):
		c.t.Fatal(what)
		return nil
	}
}

// TestKilledPrewarmMidFlightLeavesNoAgyChild re-runs the prewarm cancellation
// test in a child test binary, kills or interrupts that binary while its fake
// agy is gated, and requires the fake agy process group to be gone.
func TestKilledPrewarmMidFlightLeavesNoAgyChild(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sig           syscall.Signal
		clearStarts   string
		beforeEntered bool
		atSpawn       bool
	}{
		{name: "sigkill", sig: syscall.SIGKILL},
		{name: "sigterm", sig: syscall.SIGTERM},
		{name: "sigterm-missing-log", sig: syscall.SIGTERM, clearStarts: "remove"},
		{name: "sigterm-empty-log", sig: syscall.SIGTERM, clearStarts: "truncate"},
		{name: "sigterm-before-entered", sig: syscall.SIGTERM, beforeEntered: true},
		{name: "sigterm-at-spawn", sig: syscall.SIGTERM, atSpawn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := startPrewarmChild(t)
			deadline := time.Now().Add(10 * time.Second)
			var pid int
			if tc.atSpawn || tc.beforeEntered {
				marker := "starts.log"
				if tc.atSpawn {
					marker = "hookpid"
				}
				var markPath string
				pid, markPath = c.waitPID(marker, deadline)
				if marker == "starts.log" {
					c.startsPath = markPath
				}
				c.agyPID = pid
			} else {
				readyPath := c.waitFile("ready", deadline)
				c.startsPath = filepath.Join(filepath.Dir(readyPath), "starts.log")
				raw, err := os.ReadFile(c.startsPath)
				if err != nil {
					t.Fatal(err)
				}
				pids := strings.Fields(string(raw))
				if len(pids) == 0 {
					t.Fatal("fake agy recorded no pid")
				}
				pid, err = strconv.Atoi(pids[0])
				if err != nil || pid <= 0 {
					t.Fatalf("bad fake agy pid %q: %v", pids[0], err)
				}
				c.agyPID = pid
				if tc.clearStarts == "remove" {
					if err := os.Remove(c.startsPath); err != nil {
						t.Fatal(err)
					}
				} else if tc.clearStarts == "truncate" {
					if err := os.Truncate(c.startsPath, 0); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := c.cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			err := c.waitExit(prewarmChildExitWait, fmt.Sprintf("prewarm test binary did not exit after signal %d", int(tc.sig)))
			if tc.sig == syscall.SIGTERM {
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ee.ExitCode() != 143 {
					t.Fatalf("interrupted test binary did not run cleanup and exit 143: %v\n%s", err, c.output.String())
				}
				if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
					t.Fatalf("interrupt cleanup returned while fake agy process group %d was still alive (err=%v)", pid, err)
				}
			}
			deadline = time.Now().Add(prewarmReapKillWait)
			for {
				err := syscall.Kill(-pid, 0)
				if errors.Is(err, syscall.ESRCH) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("fake agy process group %d still alive after signal %d to the test binary (err=%v)", pid, int(tc.sig), err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// TestPrewarmHelperOffersStartsPathBeforeParentTakesOwnership pins the
// startsPath ownership handoff: the child helper writes ready only after the
// fake agy wrote its pid and reached session/new, and stays parked, so the
// parent can remove startsPath and signal it without racing the child's own
// reads or cleanup.
func TestPrewarmHelperOffersStartsPathBeforeParentTakesOwnership(t *testing.T) {
	c := startPrewarmChild(t)
	readyPath := c.waitFile("ready", time.Now().Add(10*time.Second))
	if _, err := os.Stat(filepath.Join(filepath.Dir(readyPath), "entered")); err != nil {
		t.Fatalf("helper offered startsPath before reaching session/new: %v", err)
	}
	c.startsPath = filepath.Join(filepath.Dir(readyPath), "starts.log")
	raw, err := os.ReadFile(c.startsPath)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		t.Fatal("fake agy recorded no pid before handoff")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		t.Fatalf("bad fake agy pid %q: %v", fields[0], err)
	}
	c.agyPID = pid
	if err := os.Remove(c.startsPath); err != nil {
		t.Fatal(err)
	}
	if err := c.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err = c.waitExit(prewarmChildExitWait, "helper did not exit after SIGTERM")
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 143 {
		t.Fatalf("helper did not exit 143 through interrupt cleanup after startsPath removal: %v\n%s", err, c.output.String())
	}
	if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("fake agy process group %d still alive after helper interrupt cleanup (err=%v)", pid, err)
	}
}

// TestPrewarmInterruptReapBudgetCoversChildExitWait pins that the parent's
// waitDone timeout exceeds reapStartedAgyOnInterrupt's worst case and that a
// recorded live group is reaped inside that budget.
func TestPrewarmInterruptReapBudgetCoversChildExitWait(t *testing.T) {
	if prewarmChildExitWait <= prewarmInterruptReapBudget {
		t.Fatalf("prewarmChildExitWait %s does not exceed the interrupt reap budget %s", prewarmChildExitWait, prewarmInterruptReapBudget)
	}
	if prewarmChildExitWait <= 12*time.Second {
		t.Fatalf("prewarmChildExitWait %s does not exceed the 12s worst case of two 5s kill waits plus the 2s hook wait", prewarmChildExitWait)
	}
	cmd := exec.Command("/bin/sh", "-c", "exec sleep 30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		select {
		case <-waitDone:
		case <-time.After(prewarmReapKillWait):
		}
	})
	startsPath := filepath.Join(t.TempDir(), "starts.log")
	if err := os.WriteFile(startsPath, []byte(strconv.Itoa(pgid)), 0o600); err != nil {
		t.Fatal(err)
	}
	var tracked atomic.Int64
	start := time.Now()
	reapStartedAgyOnInterrupt(startsPath, &tracked)
	if elapsed := time.Since(start); elapsed >= prewarmChildExitWait {
		t.Fatalf("reapStartedAgyOnInterrupt took %s, want under prewarmChildExitWait %s", elapsed, prewarmChildExitWait)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("recorded process group %d still alive after interrupt reap (err=%v)", pgid, err)
	}
}

func TestPrewarmMidFlightAttachesAndHandlesCancellation(t *testing.T) {
	h := startPrewarmMidFlight(t)
	h.waitEntered(t)
	if os.Args[0] == prewarmKilledHelperArgv0 {
		testPrewarmKilledMidFlightHelper(t, h)
		return
	}

	// Fire a turn that attaches to the in-flight prewarm, then cancel it before
	// prewarm finishes. It must not spawn a duplicate agy or leak the warm worker.
	reqCtx, cancel := context.WithCancel(context.Background())
	turn1Entered := make(chan struct{})
	turn1Done := make(chan int, 1)
	go func() {
		body := `{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"cancel me"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(reqCtx)
		rec := httptest.NewRecorder()
		close(turn1Entered)
		h.server.Handler().ServeHTTP(rec, req)
		turn1Done <- rec.Code
	}()
	<-turn1Entered
	// Wait briefly for Turn 1 to reach pool.acquire's <-done select while
	// prewarm is still blocked on the gate file.
	time.Sleep(50 * time.Millisecond)
	cancel()
	if code := <-turn1Done; code == http.StatusOK {
		t.Fatalf("cancelled turn 1 unexpectedly returned 200 OK")
	}

	// Release the prewarm gate; because Turn 1 abandoned it, Prewarm must park
	// the finished warm worker in p.idle for Turn 2 to reuse.
	if err := os.WriteFile(h.gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	<-h.prewarmDone

	body := `{"model":"claude-sonnet-5-5","stream":true,"messages":[{"role":"user","content":"reuse me"}]}`
	rec := httptest.NewRecorder()
	h.server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "warm-ok") {
		t.Fatalf("turn 2 after cancelled prewarm waiter failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	startsRaw, err := os.ReadFile(h.startsPath)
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
	t.Setenv("AGY_TEST_STATEFUL_LOG", logPath)

	s := &Server{WorkDir: t.TempDir()}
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
  printf '%s\n' "$line" >> "$AGY_TEST_STATEFUL_LOG"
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
        tag=$(printf '%s\n' "$line" | sed -n 's/.*\(ccmorph_tool_call_[0-9a-f][0-9a-f]*\).*/\1/p')
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"path\\":\\"/etc/hosts\\"}}</%s>"}}}}\n' "$tag" "$tag"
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
	t.Setenv("AGY_TEST_FULLCAP_LOG", logPath)
	t.Setenv("AGY_TEST_FULLCAP_STARTS", startsPath)
	t.Setenv("AGY_TEST_FULLCAP_STATE", statePath)
	script := `printf '%s\n' "$$" >> "$AGY_TEST_FULLCAP_STARTS"
sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_FULLCAP_LOG"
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
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      turn_n=1
      if [ -f "$AGY_TEST_FULLCAP_STATE" ]; then
        turn_n=$(( $(cat "$AGY_TEST_FULLCAP_STATE") + 1 ))
      fi
      printf '%s' "$turn_n" > "$AGY_TEST_FULLCAP_STATE"
      ` + extraPromptCase + `
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"msg-turn-%s","content":{"type":"text","text":"reply-%s"}}}}\n' "$sid" "$turn_n" "$turn_n"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5000,"outputTokens":200,"cachedReadTokens":20000}}}\n' "$id"
      ;;
  esac
done`
	return fakeAgy(t, script), logPath, startsPath
}

// acpLogLines returns every logged JSON-RPC request line for method.
func acpLogLines(t *testing.T, logPath, method string) []string {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.Contains(l, `"method":"`+method+`"`) {
			out = append(out, l)
		}
	}
	return out
}

// acpLinePromptText joins the text blocks of one logged session/prompt line.
func acpLinePromptText(t *testing.T, line string) string {
	t.Helper()
	var msg struct {
		Params struct {
			Prompt []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		t.Fatalf("decode session/prompt: %v", err)
	}
	var b strings.Builder
	for _, p := range msg.Params.Prompt {
		b.WriteString(p.Text)
	}
	return b.String()
}

// acpLineAppend extracts _meta.antigravity.systemPrompt.append from a logged
// session/new, session/resume or session/fork line.
func acpLineAppend(t *testing.T, line string) string {
	t.Helper()
	var msg struct {
		Params struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return ""
	}
	return msg.Params.Meta.Antigravity.SystemPrompt.Append
}

// TestACPPingPongDeltaSendsCompletedHandoff: switching away from agy and back
// replays assistant turns this ACP session never produced. They must reach agy
// as explicit completed history (never a fresh instruction to redo the work),
// while an ordinary follow-up delta stays a plain user turn.
func TestACPPingPongDeltaSendsCompletedHandoff(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	send := func(t *testing.T, messages string) {
		t.Helper()
		body := `{"model":"adapter-test-model","system":"SYS","messages":` + messages + `}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	send(t, `[{"role":"user","content":"U1"}]`)
	// The middle turn was answered by another model while agy was paused,
	// including a completed client-tool call and its result.
	foreign := `[
		{"role":"user","content":"U1"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"U2"},
		{"role":"assistant","content":[
			{"type":"text","text":"FOREIGN_REPLY"},
			{"type":"tool_use","id":"tu_f","name":"Bash","input":{"command":"ls"}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"tu_f","content":"file.txt"}
		]},
		{"role":"user","content":"U3"}
	]`
	send(t, foreign)
	// A normal follow-up continues the session the handoff left behind.
	send(t, `[
		{"role":"user","content":"U1"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"U2"},
		{"role":"assistant","content":[
			{"type":"text","text":"FOREIGN_REPLY"},
			{"type":"tool_use","id":"tu_f","name":"Bash","input":{"command":"ls"}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"tu_f","content":"file.txt"}
		]},
		{"role":"user","content":"U3"},
		{"role":"assistant","content":"reply-2"},
		{"role":"user","content":"U4"}
	]`)

	prompts := acpLogLines(t, logPath, "session/prompt")
	if len(prompts) != 3 {
		t.Fatalf("session/prompt count = %d, want 3", len(prompts))
	}
	for i, name := range []string{"turn 1", "turn 2", "turn 3"} {
		if !strings.Contains(prompts[i], `"sessionId":"sid-`) {
			t.Fatalf("%s prompt missing sessionId: %s", name, prompts[i])
		}
	}
	handoff := acpLinePromptText(t, prompts[1])
	for _, want := range []string{
		"already completed",
		"never an invocation",
		"<completed_turns_handoff>",
		"FOREIGN_REPLY",
		"[tool call Bash id=tu_f {\"command\":\"ls\"}]",
		"[tool result Bash tool_use_id=tu_f] file.txt",
		"</completed_turns_handoff>",
		"<latest_user_turn>\nuser: U3\n</latest_user_turn>",
	} {
		if !strings.Contains(handoff, want) {
			t.Fatalf("ping-pong delta missing %q:\n%s", want, handoff)
		}
	}
	block := handoff[strings.Index(handoff, "<completed_turns_handoff>"):strings.Index(handoff, "</completed_turns_handoff>")]
	if strings.Contains(block, "<ccmorph_tool_call_") {
		t.Fatalf("handoff must keep historical calls as prose, never the current XML invocation form:\n%s", block)
	}
	if !strings.Contains(block, "user: U2") {
		t.Fatalf("every turn before the latest pending user message belongs inside the handoff:\n%s", block)
	}
	if strings.Contains(handoff, "reply-1") {
		t.Fatalf("ping-pong delta resent stored history:\n%s", handoff)
	}
	if latestAt := strings.Index(handoff, "<latest_user_turn>"); latestAt < 0 || latestAt < strings.Index(handoff, "</completed_turns_handoff>") {
		t.Fatalf("latest pending user turn must follow the completed handoff:\n%s", handoff)
	}
	normal := acpLinePromptText(t, prompts[2])
	if strings.Contains(normal, "<completed_turns_handoff>") || strings.Contains(normal, "U3") {
		t.Fatalf("normal follow-up must not resend history or add a handoff:\n%s", normal)
	}
	if !strings.Contains(normal, "U4") {
		t.Fatalf("normal follow-up missing latest turn:\n%s", normal)
	}
}

// TestBuildDeltaPromptHandoffKeepsMedia: wrapping a ping-pong delta as
// completed history must not drop inline media from the turns it covers.
func TestBuildDeltaPromptHandoffKeepsMedia(t *testing.T) {
	msgs := []message{
		{Role: "user", Content: "U1"},
		{Role: "assistant", Content: "reply-1"},
		{Role: "user", Content: []any{map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": "image/png",
				"data":       "aGk=",
			},
		}}},
		{Role: "assistant", Content: "FOREIGN_REPLY"},
		{Role: "user", Content: "latest turn"},
	}
	prompt, media := buildDeltaPrompt(msgs, 2, "", nil, "")
	if len(media) != 1 || media[0].kind != "image" || media[0].payload != "aGk=" {
		t.Fatalf("handoff media = %+v, want the inline image retained", media)
	}
	for _, want := range []string{"<completed_turns_handoff>", "[attached image #1 (image/png)]", "FOREIGN_REPLY", "<latest_user_turn>\nuser: latest turn\n</latest_user_turn>"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("handoff prompt missing %q:\n%s", want, prompt)
		}
	}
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
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\\n⚠ Individual quota reached.\\n"}}}}\n' "$sid"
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
		got := resolveEffortWithFixed(messagesRequest{
			Thinking: &thinkingConfig{Type: "enabled", BudgetTokens: tc.budget},
		}, false)
		if got != tc.want {
			t.Errorf("resolveEffortWithFixed(budget=%d) = %q, want %q", tc.budget, got, tc.want)
		}
	}
	// Explicit output_config.effort still takes precedence over budget_tokens.
	if got := resolveEffortWithFixed(messagesRequest{
		OutputConfig: &outputConfig{Effort: "low"},
		Thinking:     &thinkingConfig{Type: "enabled", BudgetTokens: 64000},
	}, false); got != "low" {
		t.Errorf("explicit effort precedence = %q, want low", got)
	}

	// 2. Unsupported Anthropic server-side tools (type != custom, empty input_schema) are skipped.
	tools, allowed, _, err := resolveActiveTools([]toolDef{
		{Type: "web_search_20250305", Name: "web_search"},
		{Name: "Read", Description: "Read file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}, nil)
	if err != nil || len(tools) != 1 || tools[0].Name != "Read" || allowed["web_search"] {
		t.Fatalf("resolveActiveTools server-tool filter failed: tools=%+v allowed=%v err=%v", tools, allowed, err)
	}
	// Server-side-only tool list yields zero active tools.
	onlyServer, _, _, err := resolveActiveTools([]toolDef{{Type: "web_search_20250305", Name: "web_search"}}, nil)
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

func TestACPMultiplexedClientSharesSingleProcessAcrossConcurrentTurns(t *testing.T) {
	agy, _, startsPath := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	s.Prewarm(context.Background())

	var wg sync.WaitGroup
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			body := fmt.Sprintf(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"turn-%d"}]}`, idx)
			s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Errorf("turn %d status=%d: %s", idx, rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()

	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("client starts = %d, want 1 (all concurrent turns multiplex onto one warm process)", n)
	}
}

func TestACPSessionOwnershipOn429StopSequenceAndConcurrentTurn(t *testing.T) {
	// 1. 429 warning banner on a continued session closes the detached session,
	// evicts it from the store, keeps the warm worker alive, and forces a fresh
	// session on the next turn (never replaying a delta onto a mutated session).
	agy429, log429, starts429 := fullCapACPAgy(t, `
      if [ "$turn_n" = "2" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\\n⚠ Quota reached. Try again later.\\n"}}}}\n' "$sid"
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
	// Turn 3 retries the same request: forks from the clean turn-1 checkpoint
	// (never continuing the 429'd session directly) without restarting the worker.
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
	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue\nagy-acp path=fork" {
		t.Fatalf("path telemetry = %q, want fresh -> continue -> fork", got)
	}

	// 2. Streaming stop_sequence truncation closes and drops the unrecorded session.
	agyStop, logStop, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "1" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"type":"text","text":"hello STOP world"}}}}\n' "$sid"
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
	t.Setenv("AGY_TEST_TRANSIENT_LOG", logPath)
	t.Setenv("AGY_TEST_TRANSIENT_FAIL", failFlag)
	script := `sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_TRANSIENT_LOG"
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
      if [ -f "$AGY_TEST_TRANSIENT_FAIL" ]; then
        rm -f "$AGY_TEST_TRANSIENT_FAIL"
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"temporary upstream timeout"}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      fi
      ;;
    *'"method":"session/close"'*|*'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-1","content":{"type":"text","text":"ok"}}}}\n' "$sid"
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
        tag=$(printf '%s\n' "$line" | sed -n 's/.*\(ccmorph_tool_call_[0-9a-f][0-9a-f]*\).*/\1/p')
        # Emit two parallel tool calls: Read uses "input" with UNSORTED JSON keys
        # (z before a) and Grep uses OpenAI-style "arguments" fallback alias.
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-tools","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"z\\":1,\\"a\\":\\"foo\\"}}</%s><%s>{\\"name\\":\\"Grep\\",\\"arguments\\":{\\"pattern\\":\\"bar\\"}}</%s>"}}}}\n' "$sid" "$tag" "$tag" "$tag" "$tag"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":100,"outputTokens":20}}}\n' "$id"
        continue
      fi`)
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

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
	t.Setenv("AGY_TEST_RPC_TEST_LOG", logPath)
	script := `pending_id=""
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_RPC_TEST_LOG"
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

func TestACPCloseAllDrainsAsyncTeardowns(t *testing.T) {
	script := `while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
  esac
done
sleep 0.2`
	agy := fakeAgy(t, script)
	var pool acpPool
	c1, err := startACPClient(context.Background(), agy, "")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := startACPClient(context.Background(), agy, "")
	if err != nil {
		c1.close(true)
		t.Fatal(err)
	}
	pool.mu.Lock()
	pool.retireAsyncLocked(c1, false)
	pool.retireAsyncLocked(c2, false)
	pool.mu.Unlock()

	start := time.Now()
	pool.closeAll()
	if elapsed := time.Since(start); elapsed >= 650*time.Millisecond {
		t.Fatalf("closeAll took %v for 2x200ms async teardowns, expected parallel drain (<650ms)", elapsed)
	}
}

func TestACPRestartResumesToolSessionWithPersistedToolTag(t *testing.T) {
	// Turn 2 on Server 2 emits a tool call using Server 1's original XML tag
	// (matching agy's persisted conversation history). Server 2 must reuse that
	// persisted tool_tag across restart and parse it as tool_use.
	agy, _, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "2" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-2","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"path\\":\\"a.go\\"}}</%s>"}}}}\n' "$sid" "$AGY_TEST_S1_TAG" "$AGY_TEST_S1_TAG"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":20,"outputTokens":10}}}\n' "$id"
        continue
      fi`)
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

	s1 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	b1 := fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"start"}]}`, toolsJSON)
	rec1 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("s1 turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}
	s1.Close()

	// Read back the persisted per-session tool_tag minted by s1 on turn 1.
	raw1, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var recs1 []persistedSessionRecord
	if err := json.Unmarshal(raw1, &recs1); err != nil || len(recs1) == 0 || recs1[0].ToolTag == "" {
		t.Fatalf("expected persisted tool_tag from s1, got err=%v recs=%+v", err, recs1)
	}
	s1Tag := recs1[0].ToolTag
	t.Setenv("AGY_TEST_S1_TAG", s1Tag)

	var pathBuf bytes.Buffer
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath, PathLog: &pathBuf}
	t.Cleanup(s2.Close)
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
	c, err := startACPClient(context.Background(), agy, "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close(true)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	c.closeSession(ctx, "sid-stuck")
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

func TestACPWarmingPoolWaiterCancelAndSingleBootForConcurrentCallers(t *testing.T) {
	dir := t.TempDir()
	startsPath := filepath.Join(dir, "starts.log")
	t.Setenv("AGY_TEST_WARM_STARTS", startsPath)
	script := `printf '%s\n' "$$" >> "$AGY_TEST_WARM_STARTS"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sleep 0.3
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$$"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done`
	agy := fakeAgy(t, script)

	// 1. Waiter cancels during prewarm -> next acquire reuses the booting client (1 total start).
	var p1 acpPool
	defer p1.closeAll()
	go p1.prewarm(context.Background(), agy, "")
	deadline := time.Now().Add(2 * time.Second)
	for {
		p1.mu.Lock()
		booting := p1.booting != nil
		p1.mu.Unlock()
		if booting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prewarm never entered booting state")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := p1.acquire(cancelCtx, agy, "", nil); err == nil {
		t.Fatal("expected cancelled waiter to fail")
	}
	c, reused, err := p1.acquire(context.Background(), agy, "", nil)
	if err != nil || !reused || c == nil {
		t.Fatalf("second acquire after waiter cancel = (reused=%v, err=%v), want reused prewarmed client", reused, err)
	}
	p1.release(c)
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("client starts after waiter cancel = %d, want 1", n)
	}

	// 2. Three concurrent acquires during prewarm all share the ONE booting client.
	starts2 := filepath.Join(dir, "starts2.log")
	t.Setenv("AGY_TEST_WARM_STARTS", starts2)
	var p2 acpPool
	defer p2.closeAll()
	go p2.prewarm(context.Background(), agy, "")
	deadline = time.Now().Add(2 * time.Second)
	for {
		p2.mu.Lock()
		booting := p2.booting != nil
		p2.mu.Unlock()
		if booting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("p2 prewarm never entered booting state")
		}
		time.Sleep(5 * time.Millisecond)
	}
	var wg sync.WaitGroup
	clients := make([]*acpClient, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cl, _, err := p2.acquire(context.Background(), agy, "", nil)
			if err != nil {
				t.Errorf("acquire[%d] err: %v", idx, err)
				return
			}
			clients[idx] = cl
		}(i)
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
	for _, cl := range clients {
		if cl != clients[0] {
			t.Fatalf("expected all concurrent callers to share one multiplexed client")
		}
		p2.release(cl)
	}
	raw2, _ := os.ReadFile(starts2)
	if n := len(strings.Split(strings.TrimSpace(string(raw2)), "\n")); n != 1 {
		t.Fatalf("concurrent callers spawned %d clients, want 1", n)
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
        tag=$(printf '%s\n' "$line" | sed -n 's/.*\(ccmorph_tool_call_[0-9a-f][0-9a-f]*\).*/\1/p')
        # Truncated JSON inside tool_use input (never closes brace or tag).
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-trunc","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"path\\":\\"half"}}}}\n' "$sid" "$tag"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
        continue
      fi`)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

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

func TestACPCloseSessionRepeatedDoesNotKillHealthyClient(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, "")
	c, err := startACPClient(context.Background(), agy, t.TempDir())
	if err != nil {
		t.Fatalf("startACPClient: %v", err)
	}
	defer c.close(true)

	for i := 0; i < 20; i++ {
		c.closeSession(context.Background(), fmt.Sprintf("sid-%d", i))
		if !c.alive() || c.cancelAt.Load() != 0 {
			t.Fatalf("healthy client killed on closeSession #%d (alive=%v cancelAt=%d)", i+1, c.alive(), c.cancelAt.Load())
		}
	}

	c.cancelAt.Store(1)
	if c.alive() {
		t.Fatalf("alive() returned true after cancelAt was set")
	}
	c.cancelAt.Store(0)
}

func TestACPStartChecksCancelledCtxAndResumeAbortsOnWorkerGone(t *testing.T) {
	// startACPClient must reject an already-cancelled ctx without invoking agy.
	marker := filepath.Join(t.TempDir(), "invoked")
	agy := fakeAgy(t, `touch "`+marker+`"`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := startACPClient(ctx, agy, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("startACPClient(cancelled) err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("startACPClient invoked agy despite already-cancelled ctx")
	}

	// prepareSession path 1 (session/resume) must return errACPWorkerGone
	// immediately when the client dies and restore the untouched session to store.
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
	c, err := startACPClient(context.Background(), dieOnResume, t.TempDir())
	if err != nil {
		t.Fatalf("startACPClient: %v", err)
	}
	defer c.close(true)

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
	if _, err := c.prepareSession(context.Background(), in, &store, "."); !errors.Is(err, errACPWorkerGone) {
		t.Fatalf("prepareSession err = %v, want errACPWorkerGone", err)
	}
	if len(store.entries) != 1 || store.entries[0].sessionID != "saved-sid" {
		t.Fatalf("saved-sid should have been restored to store on client death, got %d entries", len(store.entries))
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
				pref := fmt.Sprintf("sid-%d", id%4)
				lease := store.claim(q, true, true, func(sid string) bool { return sid == pref })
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

// TestACPMultiplexedConcurrentTurnsInterleaveWithoutCrossContamination proves
// two concurrent streaming turns share one `agy acp --stdio` subprocess and
// route interleaved session/update notifications strictly by params.sessionId.
func TestACPMultiplexedConcurrentTurnsInterleaveWithoutCrossContamination(t *testing.T) {
	dir := t.TempDir()
	startsPath := filepath.Join(dir, "starts.log")
	t.Setenv("AGY_TEST_MUX_STARTS", startsPath)
	// Shell stub holds the first prompt until the second arrives, then emits
	// interleaved chunks for both sessions before answering both RPC IDs.
	script := `printf '%s\n' "$$" >> "$AGY_TEST_MUX_STARTS"
sess_n=0
p1_id=""
p1_sid=""
p1_tag=""
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"mux-sid-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      tag="B"
      case "$line" in *ALPHA*) tag="A" ;; esac
      if [ -z "$p1_id" ]; then
        p1_id="$id"; p1_sid="$sid"; p1_tag="$tag"
      else
        # Interleave updates for p1 and p2 across stdout on the single process.
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s-1-"}}}}\n' "$p1_sid" "$p1_tag"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s-1-"}}}}\n' "$sid" "$tag"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s-2"}}}}\n' "$p1_sid" "$p1_tag"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s-2"}}}}\n' "$sid" "$tag"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$p1_id"
      fi
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	bodies := []string{
		`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"ALPHA"}]}`,
		`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"BETA"}]}`,
	}
	resps := make([]string, 2)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(bodies[idx])))
			codes[idx] = rec.Code
			resps[idx] = rec.Body.String()
		}(i)
	}
	wg.Wait()

	if codes[0] != http.StatusOK || codes[1] != http.StatusOK {
		t.Fatalf("codes = %v, bodies = %v", codes, resps)
	}
	blocksA, _, _ := reassembleSSE(t, resps[0])
	blocksB, _, _ := reassembleSSE(t, resps[1])
	gotA := blocksA[0].(map[string]any)["text"].(string)
	gotB := blocksB[0].(map[string]any)["text"].(string)
	if gotA != "A-1-A-2" || gotB != "B-1-B-2" {
		t.Fatalf("interleaved replies cross-contaminated: A=%q B=%q", gotA, gotB)
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("agy starts = %d, want 1", n)
	}
}

// TestACPSessionCancelKeepsClientAliveAndPreservesFork proves cancelling an
// active prompt sends JSON-RPC session/cancel, keeps the single ACP process
// alive (no SIGTERM respawn), and leaves prior messageIds forkable.
func TestACPSessionCancelKeepsClientAliveAndPreservesFork(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	startsPath := filepath.Join(dir, "starts.log")
	entered := filepath.Join(dir, "turn2-entered")
	t.Setenv("AGY_TEST_CANCEL_LOG", logPath)
	t.Setenv("AGY_TEST_CANCEL_STARTS", startsPath)
	t.Setenv("AGY_TEST_CANCEL_ENTERED", entered)
	script := `printf '%s\n' "$$" >> "$AGY_TEST_CANCEL_STARTS"
sess_n=0
in_id=""
in_sid=""
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_CANCEL_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/fork"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-fork-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*|*'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      case "$line" in
        *HOLD_FOR_CANCEL*)
          in_id="$id"; in_sid="$sid"
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial"}}}}\n' "$sid"
          : > "$AGY_TEST_CANCEL_ENTERED"
          ;;
        *)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-ok","content":{"type":"text","text":"reply-ok"}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
          ;;
      esac
      ;;
    *'"method":"session/cancel"'*)
      if [ -n "$in_id" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled","usage":{"inputTokens":10,"outputTokens":1}}}\n' "$in_id"
        in_id=""; in_sid=""
      fi
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	// Turn 1 establishes a healthy session on the single client.
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"T1"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d: %s", rec1.Code, rec1.Body.String())
	}

	// Turn 2 (separate conversation) hangs until client cancels -> must send
	// session/cancel and keep the ACP subprocess alive.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"HOLD_FOR_CANCEL"}]}`)).WithContext(ctx)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
	}()
	waitForFile(t, entered)
	cancel()
	<-done

	// Turn 3 continues Turn 1 on the exact same alive process (starts == 1),
	// advancing Turn 1's session to 2 turns.
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"T1"},{"role":"assistant","content":"reply-ok"},{"role":"user","content":"T3"}]}`)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 after cancel status=%d: %s", rec3.Code, rec3.Body.String())
	}

	// Turn 4 rewinds back to Turn 1's assistant messageId (m-ok) and forks.
	rec4 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"T1"},{"role":"assistant","content":"reply-ok"},{"role":"user","content":"T4_FORK"}]}`)))
	if rec4.Code != http.StatusOK {
		t.Fatalf("turn 4 fork status=%d: %s", rec4.Code, rec4.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), `"method":"session/cancel"`) {
		t.Fatalf("expected session/cancel notification in ACP log:\n%s", logRaw)
	}
	if !strings.Contains(string(logRaw), `"method":"session/close"`) {
		t.Fatalf("expected cancelled session to be closed via session/close:\n%s", logRaw)
	}
	if !strings.Contains(string(logRaw), `"method":"session/fork"`) {
		t.Fatalf("expected rewind after cancel to invoke session/fork:\n%s", logRaw)
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("agy starts = %d, want 1 (session/cancel must keep client alive)", n)
	}
}

// TestACPStopSequenceSendsUpstreamSessionCancel verifies that hitting a client
// stop_sequence mid-stream immediately sends session/cancel upstream so agy
// stops generating without killing the shared client.
func TestACPStopSequenceSendsUpstreamSessionCancel(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	startsPath := filepath.Join(dir, "starts.log")
	t.Setenv("AGY_TEST_STOP_LOG", logPath)
	t.Setenv("AGY_TEST_STOP_STARTS", startsPath)
	script := `printf '%s\n' "$$" >> "$AGY_TEST_STOP_STARTS"
in_id=""
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_STOP_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-stop"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      in_id="$id"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-stop","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello STOP ignored"}}}}\n'
      ;;
    *'"method":"session/cancel"'*)
      if [ -n "$in_id" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$in_id"
        in_id=""
      fi
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"stop_sequences":["STOP"],"messages":[{"role":"user","content":"go"}]}`)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stop_reason":"stop_sequence"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), `"method":"session/cancel"`) {
		t.Fatalf("expected session/cancel after stop_sequence match:\n%s", logRaw)
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("agy starts = %d, want 1", n)
	}
}

// TestACPCleanRPCErrorKeepsClientAliveAndStderrEOFStillRetries covers both
// Phase 1 error-handling invariants:
//  1. A clean JSON-RPC error leaves the shared client alive (no respawn).
//  2. A pre-stream EOF with non-empty stderr still wraps errACPWorkerGone and
//     transparently retries once on a fresh client.
func TestACPCleanRPCErrorKeepsClientAliveAndStderrEOFStillRetries(t *testing.T) {
	dir := t.TempDir()
	startsPath := filepath.Join(dir, "starts.log")
	statePath := filepath.Join(dir, "turn.count")
	t.Setenv("AGY_TEST_ERR_STARTS", startsPath)
	t.Setenv("AGY_TEST_ERR_STATE", statePath)
	script := `printf '%s\n' "$$" >> "$AGY_TEST_ERR_STARTS"
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-err"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      n=1
      if [ -f "$AGY_TEST_ERR_STATE" ]; then n=$(( $(cat "$AGY_TEST_ERR_STATE") + 1 )); fi
      printf '%s' "$n" > "$AGY_TEST_ERR_STATE"
      case "$n" in
        1)
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"invalid model requested"}}\n' "$id"
          ;;
        2)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-err","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"alive-ok"}}}}\n'
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
          ;;
        3)
          printf 'upstream idle disconnect\n' >&2
          exit 1
          ;;
        *)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-err","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"retried-ok"}}}}\n'
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
          ;;
      esac
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	// Turn 1: clean JSON-RPC error -> 400, client stays alive.
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"bad","messages":[{"role":"user","content":"1"}]}`)))
	if rec1.Code != http.StatusBadRequest {
		t.Fatalf("turn 1 status=%d, want 400: %s", rec1.Code, rec1.Body.String())
	}

	// Turn 2: succeeds on the exact same process (starts still == 1).
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"ok","messages":[{"role":"user","content":"2"}]}`)))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "alive-ok") {
		t.Fatalf("turn 2 status=%d: %s", rec2.Code, rec2.Body.String())
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("starts after clean RPC error = %d, want 1", n)
	}

	// Turn 3: reused client crashes with non-empty stderr before streaming ->
	// wrapped errACPWorkerGone triggers one transparent retry on a fresh client!
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"ok","messages":[{"role":"user","content":"3"}]}`)))
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "retried-ok") {
		t.Fatalf("turn 3 retry after stderr EOF failed: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	startsRaw, _ = os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 2 {
		t.Fatalf("starts after stderr EOF retry = %d, want 2", n)
	}
}

func TestACPLookupSinkStrictSessionIsolation(t *testing.T) {
	c := &acpClient{
		sinks: make(map[string]*acpStreamSink),
	}
	active := newACPStreamSink(nil, nil, nil, nil, nil)
	c.sinks["sid-active"] = active

	// A notification tagged with a different sessionId must never fall back to
	// the sole active sink.
	if got := c.lookupSink("sid-old"); got != nil {
		t.Fatalf("lookupSink(sid-old) leaked active sink: %v", got)
	}
	if got := c.lookupSink("sid-active"); got != active {
		t.Fatalf("lookupSink(sid-active) = %v, want active", got)
	}
	// Legacy notification with empty sessionId still falls back when only one sink exists.
	if got := c.lookupSink(""); got != active {
		t.Fatalf("lookupSink('') = %v, want active", got)
	}
}

type blockingResponseWriter struct {
	header  http.Header
	code    int
	buf     bytes.Buffer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *blockingResponseWriter) WriteHeader(statusCode int) {
	if w.code == 0 {
		w.code = statusCode
	}
}

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	return w.buf.Write(p)
}

func (w *blockingResponseWriter) Flush() {}

func TestACPDecoupledSinkNoRaceAndNoHOLBlocking(t *testing.T) {
	// Turn A has a blocked HTTP ResponseWriter; Turn B on the same multiplexed
	// client must still complete immediately while Turn A is blocked in Write().
	script := `sess_n=0
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      # Emit multiple updates + response immediately, plus a trailing stale update
      # after the response to stress the race boundary between readLoop and HTTP handler.
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"think"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-%s","content":{"type":"text","text":"hello-%s"}}}}\n' "$sid" "$id" "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"trailing-ignored"}}}}\n' "$sid"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	bw := &blockingResponseWriter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	turnADone := make(chan struct{})
	go func() {
		defer close(turnADone)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"turn-a"}]}`))
		s.Handler().ServeHTTP(bw, req)
	}()

	select {
	case <-bw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("turn A never entered blocking Write")
	}

	// While Turn A is blocked in its HTTP Write(), Turn B must complete cleanly
	// without being head-of-line blocked by readLoop.
	turnBDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"turn-b"}]}`)))
		turnBDone <- rec.Code
	}()

	select {
	case code := <-turnBDone:
		if code != http.StatusOK {
			t.Fatalf("turn B status = %d, want 200", code)
		}
	case <-time.After(3 * time.Second):
		close(bw.release)
		t.Fatal("turn B was head-of-line blocked by turn A's slow ResponseWriter")
	}

	close(bw.release)
	<-turnADone
}

func TestACPRetireAsyncConcurrentCloseAllNoRace(t *testing.T) {
	script := `while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
  esac
done`
	agy := fakeAgy(t, script)
	var pool acpPool
	c, err := startACPClient(context.Background(), agy, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	pool.client = c
	pool.idleGen = 7
	pool.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		// Stale idle generation must be a no-op.
		pool.evictIdle(c, 6)
		pool.evictIdle(c, 7)
	}()
	go func() {
		defer wg.Done()
		pool.evictClient(c, false)
	}()
	go func() {
		defer wg.Done()
		pool.closeAll()
	}()
	wg.Wait()
}

func TestACPCloseUnblocksWedgedStdinWrite(t *testing.T) {
	// Subprocess replies to initialize, then stops reading stdin completely so
	// a large write fills the OS pipe buffer and blocks inside stdin.Write.
	script := `IFS= read -r line
id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
exec sleep 30`
	c, err := startACPClient(context.Background(), fakeAgy(t, script), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	big := strings.Repeat("x", 512*1024)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	writeDone := make(chan error, 1)
	go func() {
		_, werr := c.roundTrip(ctx, "session/prompt", map[string]any{"data": big}, "", nil)
		writeDone <- werr
	}()

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected error from wedged stdin write")
		}
	case <-time.After(3 * time.Second):
		c.close(true)
		t.Fatal("ctx-cancelled wedged stdin write did not unblock")
	}
	if c.alive() {
		t.Fatal("client must be marked dead after failed/cancelled stdin write")
	}

	closeDone := make(chan struct{})
	go func() {
		c.close(true)
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("c.close(true) deadlocked on wedged subprocess")
	}
}

func TestACPSetModelFailureDoesNotMarkLoadedAndClosesFresh(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	failFlag := filepath.Join(dir, "fail-set-model")
	if err := os.WriteFile(failFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGY_TEST_SM_LOG", logPath)
	t.Setenv("AGY_TEST_SM_FAIL", failFlag)

	script := `sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_SM_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*)
      if [ -f "$AGY_TEST_SM_FAIL" ]; then
        rm -f "$AGY_TEST_SM_FAIL"
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"temporary model switch error"}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      fi
      ;;
    *'"method":"session/resume"'*|*'"method":"session/close"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-1","content":{"type":"text","text":"ok"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done`
	agy := fakeAgy(t, script)
	storePath := filepath.Join(dir, "sessions.json")

	// 1. Fresh turn where set_model fails: fresh session must be closed via session/close.
	s1 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	rec1 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"U1"}]}`)))
	if rec1.Code == http.StatusOK {
		t.Fatalf("expected error on failed set_model, got 200")
	}
	// Retry fresh turn succeeds and seeds persisted session in storePath.
	rec2 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"U1"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("seed turn failed: %d %s", rec2.Code, rec2.Body.String())
	}
	s1.Close()

	// 2. Restarted server attempts resume -> set_model fails once -> session is
	// restored to store AND NOT marked loaded, so the immediate retry must call
	// session/resume + session/set_model + session/set_config_option again!
	if err := os.WriteFile(failFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s2.Close)
	body2 := `{"model":"claude-opus-5-5","output_config":{"effort":"high"},"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"ok"},{"role":"user","content":"U2"}]}`
	recFail := httptest.NewRecorder()
	s2.Handler().ServeHTTP(recFail, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body2)))
	if recFail.Code == http.StatusOK {
		t.Fatalf("expected resumed set_model failure, got 200")
	}
	recRetry := httptest.NewRecorder()
	s2.Handler().ServeHTTP(recRetry, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body2)))
	if recRetry.Code != http.StatusOK {
		t.Fatalf("retry after resumed set_model failure failed: %d %s", recRetry.Code, recRetry.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	logStr := string(logRaw)
	if !strings.Contains(logStr, `"method":"session/close"`) {
		t.Fatalf("expected session/close for unprompted fresh session:\n%s", logStr)
	}
	if n := strings.Count(logStr, `"method":"session/resume"`); n != 2 {
		t.Fatalf("session/resume count = %d, want 2 (retry must re-resume + set_model instead of skipping):\n%s", n, logStr)
	}
	if !strings.Contains(logStr, `"configId":"thought_level"`) {
		t.Fatalf("retry skipped setEffort after failed set_model:\n%s", logStr)
	}
}

func TestACPErrorLRUEvictionAndStopReasonPropagation(t *testing.T) {
	t.Run("non-streaming tool_use plus stop_sequence drops session and closes it", func(t *testing.T) {
		agy, logPath, _ := fullCapACPAgy(t, `
      if [ "$turn_n" = "1" ]; then
        tag=$(printf '%s\n' "$line" | sed -n 's/.*\(ccmorph_tool_call_[0-9a-f][0-9a-f]*\).*/\1/p')
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-1","content":{"type":"text","text":"<%s>{\\"name\\":\\"Read\\",\\"input\\":{\\"path\\":\\"a.go\\"}}</%s> tail STOP ignored"}}}}\n' "$sid" "$tag" "$tag"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
        continue
      fi`)
		s := &Server{Agy: agy, WorkDir: t.TempDir()}
		t.Cleanup(s.Close)

		toolsJSON := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
		body := fmt.Sprintf(`{"model":"claude-opus-5-5","stop_sequences":["STOP"],"tools":%s,"messages":[{"role":"user","content":"go"}]}`, toolsJSON)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"stop_reason":"tool_use"`) || strings.Contains(rec.Body.String(), "ignored") {
			t.Fatalf("expected truncated tool_use response without 'ignored', got: %s", rec.Body.String())
		}
		if len(s.pool.store.entries) != 0 {
			t.Fatalf("stop_sequence turn leaked into store: %d entries", len(s.pool.store.entries))
		}
		logRaw, _ := os.ReadFile(logPath)
		if !strings.Contains(string(logRaw), `"method":"session/close"`) {
			t.Fatalf("expected session/close for non-streaming stop_sequence:\n%s", logRaw)
		}
	})

	t.Run("upstream max_tokens and refusal propagate and unexpected cancelled errors without commit", func(t *testing.T) {
		agy, logPath, _ := fullCapACPAgy(t, `
      case "$turn_n" in
        1)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-1","content":{"type":"text","text":"cut off"}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"max_tokens","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
          continue
          ;;
        2)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-2","content":{"type":"text","text":"cannot do"}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"refusal","usage":{"inputTokens":10,"outputTokens":5}}}\n' "$id"
          continue
          ;;
        3)
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled","usage":{"inputTokens":10,"outputTokens":0}}}\n' "$id"
          continue
          ;;
      esac`)
		s := &Server{Agy: agy, WorkDir: t.TempDir()}
		t.Cleanup(s.Close)

		rec1 := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"m1"}]}`)))
		if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), `"stop_reason":"max_tokens"`) {
			t.Fatalf("turn 1 want stop_reason=max_tokens: %d %s", rec1.Code, rec1.Body.String())
		}

		rec2 := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"m2"}]}`)))
		if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"stop_reason":"refusal"`) {
			t.Fatalf("turn 2 want stop_reason=refusal: %d %s", rec2.Code, rec2.Body.String())
		}

		beforeCount := len(s.pool.store.entries)
		rec3 := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"m3"}]}`)))
		if rec3.Code == http.StatusOK {
			t.Fatalf("unexpected upstream cancelled returned 200 OK: %s", rec3.Body.String())
		}
		if len(s.pool.store.entries) != beforeCount {
			t.Fatalf("unexpected cancelled committed session into store")
		}
		logRaw, _ := os.ReadFile(logPath)
		if !strings.Contains(string(logRaw), `"method":"session/close"`) {
			t.Fatalf("expected session/close on unexpected upstream cancel:\n%s", logRaw)
		}
	})

	t.Run("store LRU eviction closes evicted upstream session", func(t *testing.T) {
		agy, logPath, _ := fullCapACPAgy(t, "")
		s := &Server{Agy: agy, WorkDir: t.TempDir()}
		t.Cleanup(s.Close)

		// Pre-fill 64 loaded sessions in store and client, then run 1 fresh turn
		// so the 65th commit evicts the oldest entry and triggers session/close.
		c, _, err := s.pool.acquire(context.Background(), agy, s.WorkDir, nil)
		if err != nil {
			t.Fatal(err)
		}
		s.pool.release(c)

		for i := 0; i < acpMaxStoredSessions; i++ {
			evID := fmt.Sprintf("sid-old-%d", i)
			c.markLoaded(evID, [32]byte{})
			s.pool.store.upsert(&acpSession{
				sessionID: evID,
				updatedAt: int64(100 + i),
			})
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"trigger-evict"}]}`)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d: %s", rec.Code, rec.Body.String())
		}
		logRaw, _ := os.ReadFile(logPath)
		if !strings.Contains(string(logRaw), `"method":"session/close"`) || !strings.Contains(string(logRaw), `"sessionId":"sid-old-0"`) {
			t.Fatalf("expected LRU eviction to close sid-old-0:\n%s", logRaw)
		}
	})
}

func TestACPForkUsesToolSetActiveAtForkPoint(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

	toolRead := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	toolReadGrep := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},{"name":"Grep","description":"Search","input_schema":{"type":"object","properties":{"pattern":{"type":"string"}}}}]`

	// Turn 1: [Read]
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"U1"}]}`, toolRead))))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1: %d %s", rec1.Code, rec1.Body.String())
	}
	// Turn 2: continues and adds [Grep]
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U2"}]}`, toolReadGrep))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2: %d %s", rec2.Code, rec2.Body.String())
	}
	// Turn 3: rewinds to Turn 1's assistant reply WITH [Read, Grep]. Since Turn 1
	// only had [Read] in its context, the forked delta MUST inject Grep!
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U3_FORK"}]}`, toolReadGrep))))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 fork: %d %s", rec3.Code, rec3.Body.String())
	}

	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue\nagy-acp path=fork" {
		t.Fatalf("paths = %q, want fresh -> continue -> fork", got)
	}
	logRaw, _ := os.ReadFile(logPath)
	var forkPrompt string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(l, `"method":"session/prompt"`) && strings.Contains(l, "U3_FORK") {
			forkPrompt = l
		}
	}
	if !strings.Contains(forkPrompt, "Newly available client tools") || !strings.Contains(forkPrompt, "Grep") {
		t.Fatalf("fork prompt missing Grep added after fork point:\n%s", forkPrompt)
	}
}

func TestACPLargeStdoutLineExceeding4MiB(t *testing.T) {
	// Verify bufio.Reader in readLoop cleanly processes a >4.5 MiB JSON-RPC line
	// without breaking the multiplexed client.
	script := `while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-big"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-big","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"'
      head -c 4718592 /dev/zero | tr '\0' 'A'
      printf '"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":10}}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"big"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("large line status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() < 4718592 {
		t.Fatalf("large line body len = %d, want >= 4718592", rec.Body.Len())
	}
}

func TestRCGzipAndDeflateRequestBodies(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	plain := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"compressed hello"}]}`)

	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write(plain)
	_ = gw.Close()

	var zlBuf bytes.Buffer
	zw := zlib.NewWriter(&zlBuf)
	_, _ = zw.Write(plain)
	_ = zw.Close()

	var rawBuf bytes.Buffer
	fw, _ := flate.NewWriter(&rawBuf, flate.DefaultCompression)
	_, _ = fw.Write(plain)
	_ = fw.Close()

	for _, tc := range []struct {
		name string
		enc  string
		body []byte
	}{
		{"gzip", "gzip", gzBuf.Bytes()},
		{"x-gzip", "x-gzip", gzBuf.Bytes()},
		{"deflate-zlib", "deflate", zlBuf.Bytes()},
		{"deflate-raw", "deflate", rawBuf.Bytes()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, ep := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
				req := httptest.NewRequest(http.MethodPost, ep, bytes.NewReader(tc.body))
				req.Header.Set("Content-Encoding", tc.enc)
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s status=%d: %s", tc.name, ep, rec.Code, rec.Body.String())
				}
			}
		})
	}

	// Unsupported encoding returns 415.
	reqBad := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(plain))
	reqBad.Header.Set("Content-Encoding", "br")
	recBad := httptest.NewRecorder()
	s.Handler().ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("br encoding status=%d, want 415", recBad.Code)
	}
}

func TestACPPreWriteCancelAndDeadlineRacePreserveSharedClient(t *testing.T) {
	agy, _, startsPath := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	c, _, err := s.pool.acquire(context.Background(), agy, s.WorkDir, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Pre-write cancellation while waiting for writeMu must NOT mark client
	// dead or kill the shared subprocess.
	c.writeMu.Lock()
	ctxB, cancelB := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, rerr := c.roundTrip(ctxB, "session/new", map[string]any{"cwd": ".", "mcpServers": []any{}}, "", nil)
		errCh <- rerr
	}()
	time.Sleep(20 * time.Millisecond)
	cancelB()
	c.writeMu.Unlock()

	if rerr := <-errCh; !errors.Is(rerr, context.Canceled) {
		t.Fatalf("pre-write cancel err = %v, want context.Canceled", rerr)
	}
	if !c.alive() {
		t.Fatal("pre-write ctx cancellation wrongly marked healthy client dead")
	}

	// 2. Rapid cancel-after-write cycles must never leave a stale SetWriteDeadline
	// poisoning the next healthy write.
	for i := 0; i < 40; i++ {
		ctxLoop, cancelLoop := context.WithCancel(context.Background())
		_ = c.send(ctxLoop, map[string]any{"jsonrpc": "2.0", "method": "noop"})
		cancelLoop()
	}
	s.pool.release(c)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"still alive"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthy turn after cancel storm failed: %d %s", rec.Code, rec.Body.String())
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("agy starts = %d, want 1 (shared client must stay alive)", n)
	}
}

func TestACPDynamicEffortClampingAndCaching(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	t.Setenv("AGY_TEST_EFF_LOG", logPath)
	script := `sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_EFF_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      case "$line" in
        *'"value":"max"'*)
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"Thinking level \\"max\\" is not offered for model \\"Claude Opus 5.5\\""}}\n' "$id"
          ;;
        *'"value":"xhigh"'*)
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"Thinking level \\"xhigh\\" is not offered for model \\"Claude Opus 5.5\\""}}\n' "$id"
          ;;
        *)
          printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
          ;;
      esac
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-1","content":{"type":"text","text":"clamped-ok"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2}}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	// Turn 1: /effort max on claude-opus-5-5 clamps max -> xhigh -> high cleanly.
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","output_config":{"effort":"max"},"messages":[{"role":"user","content":"U1"}]}`)))
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "clamped-ok") {
		t.Fatalf("turn 1 clamped effort failed: %d %s", rec1.Code, rec1.Body.String())
	}

	// Turn 2 (new session): cached clamp sends "high" immediately with zero extra max/xhigh rejections.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-opus-5-5","output_config":{"effort":"max"},"messages":[{"role":"user","content":"U2"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 cached clamp failed: %d %s", rec2.Code, rec2.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	if n := strings.Count(string(logRaw), `"value":"max"`); n != 1 {
		t.Fatalf("expected cached clamp to try 'max' only once, got %d:\n%s", n, logRaw)
	}
	if n := strings.Count(string(logRaw), `"value":"high"`); n != 2 {
		t.Fatalf("expected 'high' sent twice, got %d:\n%s", n, logRaw)
	}
}

func TestACPForkRewindBeforeToolSearchWithFewerTools(t *testing.T) {
	agy, _, _ := fullCapACPAgy(t, "")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

	toolRead := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	toolReadGrep := `[{"name":"Read","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},{"name":"Grep","description":"Search","input_schema":{"type":"object","properties":{"pattern":{"type":"string"}}}}]`

	// Turn 1: [Read]
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"U1"}]}`, toolRead))))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1: %d", rec1.Code)
	}
	// Turn 2: ToolSearch adds [Grep]
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U2"}]}`, toolReadGrep))))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2: %d", rec2.Code)
	}
	// Turn 3: /rewind back to Turn 1 with ONLY [Read] (fewer tools than Turn 2!) -> MUST fork!
	rec3 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(fmt.Sprintf(`{"model":"claude-opus-5-5","tools":%s,"messages":[{"role":"user","content":"U1"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"U3_REWIND"}]}`, toolRead))))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 rewind fork: %d %s", rec3.Code, rec3.Body.String())
	}
	if got := strings.TrimSpace(pathBuf.String()); got != "agy-acp path=fresh\nagy-acp path=continue\nagy-acp path=fork" {
		t.Fatalf("paths = %q, want fresh -> continue -> fork", got)
	}
}

func TestACP30ConcurrentSessionsWithGzipCancelAndKeepalive(t *testing.T) {
	origPing := ssePingInterval
	ssePingInterval = 30 * time.Millisecond
	t.Cleanup(func() { ssePingInterval = origPing })

	dir := t.TempDir()
	startsPath := filepath.Join(dir, "starts.log")
	t.Setenv("AGY_TEST_CONC30_STARTS", startsPath)
	script := `printf '%s\n' "$$" >> "$AGY_TEST_CONC30_STARTS"
sess_n=0
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      sess_n=$((sess_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-30-%s"}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*|*'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      tok=$(printf '%s\n' "$line" | sed -n 's/.*\(SESS_[0-9][0-9]\).*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-%s","content":{"type":"text","text":"%s_OK"}}}}\n' "$sid" "$id" "$tok"
      if [ "$tok" = "SESS_00" ]; then
        sleep 0.08
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":20,"outputTokens":5}}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	const N = 30
	var wg sync.WaitGroup
	errs := make(chan error, N)
	var sawPing atomic.Bool
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok := fmt.Sprintf("SESS_%02d", idx)
			raw := []byte(fmt.Sprintf(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"echo %s"}]}`, tok))
			var body []byte
			enc := ""
			if idx%2 == 0 {
				var buf bytes.Buffer
				gw := gzip.NewWriter(&buf)
				_, _ = gw.Write(raw)
				_ = gw.Close()
				body = buf.Bytes()
				enc = "gzip"
			} else {
				body = raw
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			if enc != "" {
				req.Header.Set("Content-Encoding", enc)
			}
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tok+"_OK") {
				errs <- fmt.Errorf("%s failed: status=%d body=%s", tok, rec.Code, rec.Body.String())
				return
			}
			if idx == 0 && strings.Contains(rec.Body.String(), "event: ping") {
				sawPing.Store(true)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if !sawPing.Load() {
		t.Fatal("expected idle SSE ping keepalive during slow turn SESS_00")
	}
	if len(s.pool.store.entries) != N {
		t.Fatalf("stored sessions = %d, want %d", len(s.pool.store.entries), N)
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("agy starts = %d, want 1 across 30 concurrent sessions", n)
	}
}

func TestACPBeginShutdownSkipsCloseSession(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	c, _, err := s.pool.acquire(context.Background(), agy, s.WorkDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.pool.release(c)

	s.BeginShutdown()
	c.closeSession(context.Background(), "sid-skip-me")

	logRaw, _ := os.ReadFile(logPath)
	if strings.Contains(string(logRaw), `"method":"session/close"`) {
		t.Fatalf("expected BeginShutdown to skip session/close:\n%s", logRaw)
	}
}

func TestPrepareStrictACPDirIsolatesConfigAndSyncsAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	userGemini := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(filepath.Join(userGemini, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(userGemini, "antigravity-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	// User personal hooks and MCP config must NOT leak into the isolated --gemini-dir.
	if err := os.WriteFile(filepath.Join(userGemini, "config", "mcp_config.json"), []byte(`{"mcpServers":{"foo":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userGemini, "config", "hooks.json"), []byte(`{"moshi-hook":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userGemini, "settings.json"), []byte(`{"hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srcToken := filepath.Join(userGemini, "antigravity-cli", "antigravity-oauth-token")
	if err := os.WriteFile(srcToken, []byte("token-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	srcAccounts := filepath.Join(userGemini, "google_accounts.json")
	if err := os.WriteFile(srcAccounts, []byte(`{"active":"a@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	gdir, err := prepareStrictACPDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		filepath.Join(gdir, "config"),
		filepath.Join(gdir, "settings.json"),
	} {
		if _, err := os.Lstat(forbidden); !os.IsNotExist(err) {
			t.Fatalf("expected %s to stay absent in isolated dir, err=%v", forbidden, err)
		}
	}
	dstToken := filepath.Join(gdir, "antigravity-cli", "antigravity-oauth-token")
	if target, err := os.Readlink(dstToken); err != nil || target != srcToken {
		t.Fatalf("token symlink = %q (err=%v), want %q", target, err, srcToken)
	}
	if target, err := os.Readlink(filepath.Join(gdir, "google_accounts.json")); err != nil || target != srcAccounts {
		t.Fatalf("accounts symlink = %q (err=%v), want %q", target, err, srcAccounts)
	}

	// Case 1: agy replaces dstToken via atomic rename with a newer refreshed token.
	if err := os.Remove(dstToken); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstToken, []byte("token-v2-refreshed"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_ = os.Chtimes(srcToken, now.Add(-time.Minute), now.Add(-time.Minute))
	_ = os.Chtimes(dstToken, now, now)

	if _, err := prepareStrictACPDir(); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(dstToken); err != nil || target != srcToken {
		t.Fatalf("after refresh sync, token symlink = %q (err=%v), want %q", target, err, srcToken)
	}
	gotSrc, _ := os.ReadFile(srcToken)
	if string(gotSrc) != "token-v2-refreshed" {
		t.Fatalf("srcToken = %q, want token-v2-refreshed", string(gotSrc))
	}

	// Case 2: user runs `agy login` (srcToken is newer than regular dstToken).
	if err := os.Remove(dstToken); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstToken, []byte("token-stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcToken, []byte("token-v3-relogin"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dstToken, now.Add(-time.Minute), now.Add(-time.Minute))
	_ = os.Chtimes(srcToken, now.Add(time.Minute), now.Add(time.Minute))

	if _, err := prepareStrictACPDir(); err != nil {
		t.Fatal(err)
	}
	gotSrc, _ = os.ReadFile(srcToken)
	if string(gotSrc) != "token-v3-relogin" {
		t.Fatalf("srcToken after relogin = %q, want token-v3-relogin", string(gotSrc))
	}
	if target, err := os.Readlink(dstToken); err != nil || target != srcToken {
		t.Fatalf("after relogin, token symlink = %q (err=%v), want %q", target, err, srcToken)
	}

	// Case 3: user logs out (srcToken removed) -> dangling symlink cleaned up.
	if err := os.Remove(srcToken); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareStrictACPDir(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dstToken); !os.IsNotExist(err) {
		t.Fatalf("expected dangling symlink %s removed, err=%v", dstToken, err)
	}
}

func TestACPLongHistorySeedsSystemPromptAndSurvivesResumeAndFork(t *testing.T) {
	origLimit := acpMaxPromptBytes
	acpMaxPromptBytes = 240
	t.Cleanup(func() { acpMaxPromptBytes = origLimit })

	agy, logPath, _ := fullCapACPAgy(t, "")
	storePath := filepath.Join(t.TempDir(), ".agy-acp-sessions.json")
	s := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s.Close)

	longPrior := "PRIOR_CANARY_HEAD " + strings.Repeat("history-word ", 30) + "PRIOR_CANARY_TAIL"
	turn1Body := map[string]any{
		"model":  "gemini-4-neon-medium",
		"system": "BASE_SYS_MARKER",
		"messages": []map[string]any{
			{"role": "user", "content": longPrior},
			{"role": "assistant", "content": "Understood prior context."},
			{"role": "user", "content": "SHORT_LATEST_TURN"},
		},
	}
	raw1, _ := json.Marshal(turn1Body)
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw1)))
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "reply-1") {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Turn 2: normal continuation on the seeded session.
	turn2Msgs := append(append([]map[string]any{}, turn1Body["messages"].([]map[string]any)...),
		map[string]any{"role": "assistant", "content": "reply-1"},
		map[string]any{"role": "user", "content": "FOLLOW_UP_TURN_2"},
	)
	raw2, _ := json.Marshal(map[string]any{"model": "gemini-4-neon-medium", "system": "BASE_SYS_MARKER", "messages": turn2Msgs})
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw2)))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "reply-2") {
		t.Fatalf("turn 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// Persisted session store must record seed_prefix_len=2 and zero prompt text.
	persisted, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read persisted store: %v", err)
	}
	if !strings.Contains(string(persisted), `"seed_prefix_len":2`) {
		t.Fatalf("persisted store missing seed_prefix_len=2: %s", persisted)
	}
	if strings.Contains(string(persisted), "PRIOR_CANARY_HEAD") {
		t.Fatalf("persisted store leaked prompt text: %s", persisted)
	}

	// Restart Server and send Turn 3 -> session/resume must reconstruct the exact
	// same seeded systemPrompt.append from seed_prefix_len.
	s.Close()
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s2.Close)

	turn3Msgs := append(append([]map[string]any{}, turn2Msgs...),
		map[string]any{"role": "assistant", "content": "reply-2"},
		map[string]any{"role": "user", "content": "AFTER_RESTART_TURN_3"},
	)
	raw3, _ := json.Marshal(map[string]any{"model": "gemini-4-neon-medium", "system": "BASE_SYS_MARKER", "messages": turn3Msgs})
	rec3 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw3)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("turn 3 resume status=%d body=%s", rec3.Code, rec3.Body.String())
	}

	// Turn 4: /rewind fork back to Turn 1's assistant message must also send the
	// exact same seeded systemPrompt.append.
	forkMsgs := append(append([]map[string]any{}, turn1Body["messages"].([]map[string]any)...),
		map[string]any{"role": "assistant", "content": "reply-1"},
		map[string]any{"role": "user", "content": "FORKED_BRANCH_TURN"},
	)
	raw4, _ := json.Marshal(map[string]any{"model": "gemini-4-neon-medium", "system": "BASE_SYS_MARKER", "messages": forkMsgs})
	rec4 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw4)))
	if rec4.Code != http.StatusOK {
		t.Fatalf("turn 4 fork status=%d body=%s", rec4.Code, rec4.Body.String())
	}

	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	extractAppend := func(line string) string {
		var msg struct {
			Params struct {
				Meta struct {
					Antigravity struct {
						SystemPrompt struct {
							Append string `json:"append"`
						} `json:"systemPrompt"`
					} `json:"antigravity"`
				} `json:"_meta"`
			} `json:"params"`
		}
		_ = json.Unmarshal([]byte(line), &msg)
		return msg.Params.Meta.Antigravity.SystemPrompt.Append
	}
	var newAppends, resumeAppends, forkAppends, promptTexts []string
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		switch {
		case strings.Contains(l, `"method":"session/new"`):
			newAppends = append(newAppends, extractAppend(l))
		case strings.Contains(l, `"method":"session/resume"`):
			resumeAppends = append(resumeAppends, extractAppend(l))
		case strings.Contains(l, `"method":"session/fork"`):
			forkAppends = append(forkAppends, extractAppend(l))
		case strings.Contains(l, `"method":"session/prompt"`):
			var msg struct {
				Params struct {
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			_ = json.Unmarshal([]byte(l), &msg)
			for _, b := range msg.Params.Prompt {
				promptTexts = append(promptTexts, b.Text)
			}
		}
	}
	if len(newAppends) != 1 {
		t.Fatalf("session/new count = %d, want 1", len(newAppends))
	}
	if !strings.Contains(newAppends[0], "BASE_SYS_MARKER") ||
		!strings.Contains(newAppends[0], "PRIOR_CANARY_HEAD") ||
		!strings.Contains(newAppends[0], "PRIOR_CANARY_TAIL") {
		t.Fatalf("session/new systemPrompt.append missing base sys or prior transcript: %q", newAppends[0])
	}
	if len(resumeAppends) != 1 || resumeAppends[0] != newAppends[0] {
		t.Fatalf("session/resume systemPrompt.append mismatch:\ngot:  %q\nwant: %q", resumeAppends, newAppends[0])
	}
	if len(forkAppends) != 1 || forkAppends[0] != newAppends[0] {
		t.Fatalf("session/fork systemPrompt.append mismatch:\ngot:  %q\nwant: %q", forkAppends, newAppends[0])
	}
	for i, pt := range promptTexts {
		if len(pt) > acpMaxPromptBytes {
			t.Fatalf("session/prompt #%d exceeded acpMaxPromptBytes (%d > %d): %q", i, len(pt), acpMaxPromptBytes, pt)
		}
	}
	if !strings.Contains(promptTexts[0], "SHORT_LATEST_TURN") || strings.Contains(promptTexts[0], "PRIOR_CANARY_HEAD") {
		t.Fatalf("first session/prompt should contain only final turn, got: %q", promptTexts[0])
	}
}

func TestACPOversizedSingleTurnAndDeltaFallBackAndNoAppendReturns400(t *testing.T) {
	origLimit := acpMaxPromptBytes
	acpMaxPromptBytes = 200
	t.Cleanup(func() { acpMaxPromptBytes = origLimit })

	// 1. Giant single user turn (> acpMaxPromptBytes) with systemPrompt.append:
	//    seeds all messages into systemPrompt.append and sends short continue cue,
	//    then next short turn continues in place; an oversized continue delta falls
	//    back to a fresh seeded session instead of truncating.
	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	giantMsg := "GIANT_HEAD " + strings.Repeat("payload ", 40) + "GIANT_TAIL"
	raw1, _ := json.Marshal(map[string]any{
		"model":    "gemini-4-neon-medium",
		"messages": []map[string]any{{"role": "user", "content": giantMsg}},
	})
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("giant single turn status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Next turn with an oversized delta (> acpMaxPromptBytes) must fall back to
	// seeded fresh instead of sending an over-limit session/prompt.
	giantDelta := "DELTA_HEAD " + strings.Repeat("tool-output ", 35) + "DELTA_TAIL"
	raw2, _ := json.Marshal(map[string]any{
		"model": "gemini-4-neon-medium",
		"messages": []map[string]any{
			{"role": "user", "content": giantMsg},
			{"role": "assistant", "content": "reply-1"},
			{"role": "user", "content": giantDelta},
		},
	})
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("giant delta fallback status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	newCount := 0
	for _, l := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(l, `"method":"session/new"`) {
			newCount++
		}
		if strings.Contains(l, `"method":"session/prompt"`) {
			var msg struct {
				Params struct {
					Prompt []struct {
						Text string `json:"text"`
					} `json:"prompt"`
				} `json:"params"`
			}
			_ = json.Unmarshal([]byte(l), &msg)
			for _, b := range msg.Params.Prompt {
				if len(b.Text) > acpMaxPromptBytes {
					t.Fatalf("session/prompt exceeded acpMaxPromptBytes (%d > %d)", len(b.Text), acpMaxPromptBytes)
				}
			}
		}
	}
	if newCount != 2 {
		t.Fatalf("expected 2 fresh seeded sessions (giant first turn + giant delta fallback), got %d:\n%s", newCount, logRaw)
	}

	// 2. Without systemPrompt.append capability, an oversized prompt must fail
	//    loudly with Anthropic HTTP 400 invalid_request_error ("prompt is too long")
	//    so Claude Code triggers native auto-compact rather than silently truncating.
	noAppendAgy := fakeAgy(t, `
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"s-no-append"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      exit 99
      ;;
  esac
done
`)
	sNoAppend := &Server{Agy: noAppendAgy, WorkDir: t.TempDir()}
	t.Cleanup(sNoAppend.Close)
	// Single-turn overflow on a no-append worker returns a distinct 400 error
	// (compaction cannot shrink a single turn).
	rec3 := httptest.NewRecorder()
	sNoAppend.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw1)))
	if rec3.Code != http.StatusBadRequest ||
		!strings.Contains(rec3.Body.String(), `"invalid_request_error"`) ||
		!strings.Contains(rec3.Body.String(), "exceed agy limit") {
		t.Fatalf("expected 400 invalid_request_error exceed agy limit for single oversized turn, got status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	// Multi-turn history overflow with a small latest turn on a no-append worker
	// returns Anthropic-shaped "prompt is too long: X tokens > Y maximum" so
	// clients can size compaction.
	rawCompactable, _ := json.Marshal(map[string]any{
		"model": "adapter-test-model",
		"messages": []map[string]any{
			{"role": "user", "content": giantMsg},
			{"role": "assistant", "content": "reply-1"},
			{"role": "user", "content": "short latest"},
		},
	})
	rec4 := httptest.NewRecorder()
	sNoAppend.Handler().ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawCompactable)))
	if rec4.Code != http.StatusBadRequest ||
		!strings.Contains(rec4.Body.String(), `"invalid_request_error"`) ||
		!strings.Contains(rec4.Body.String(), "prompt is too long:") ||
		!strings.Contains(rec4.Body.String(), "maximum") {
		t.Fatalf("expected 400 Anthropic-shaped prompt is too long for compactable multi-turn overflow, got status=%d body=%s", rec4.Code, rec4.Body.String())
	}
	// An oversized *latest* turn cannot be compacted away: the latest turn alone
	// already exceeds the cap, so the client must get the non-compaction error
	// instead of a "prompt is too long" that starts a fruitless compact loop.
	rawOversizedLatest, _ := json.Marshal(map[string]any{
		"model": "adapter-test-model",
		"messages": []map[string]any{
			{"role": "user", "content": "brief"},
			{"role": "assistant", "content": "reply-1"},
			{"role": "user", "content": giantDelta},
		},
	})
	rec5 := httptest.NewRecorder()
	sNoAppend.Handler().ServeHTTP(rec5, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawOversizedLatest)))
	if rec5.Code != http.StatusBadRequest ||
		!strings.Contains(rec5.Body.String(), `"invalid_request_error"`) ||
		!strings.Contains(rec5.Body.String(), "exceed agy limit") ||
		strings.Contains(rec5.Body.String(), "prompt is too long") {
		t.Fatalf("expected 400 non-compaction exceed agy limit for oversized latest turn, got status=%d body=%s", rec5.Code, rec5.Body.String())
	}
}

func TestServerHealthAndModelsExposeCoreIdentityHeader(t *testing.T) {
	agy := fakeAgy(t, `
if [ "$1" = "models" ]; then
  printf 'gemini-4-neon-medium   Gemini 4 Neon\n'
  exit 0
fi
`)
	s := &Server{Agy: agy, BinaryID: "deadbeef12345678"}
	recH := httptest.NewRecorder()
	s.Handler().ServeHTTP(recH, httptest.NewRequest(http.MethodGet, "/health", nil))
	if recH.Code != http.StatusOK || recH.Header().Get(util.CoreIdentityHeader) != s.BinaryID || recH.Header().Get(util.DriverIdentityHeader) != s.BinaryID {
		t.Fatalf("/health status=%d header=%q", recH.Code, recH.Header().Get(util.CoreIdentityHeader))
	}
	recM := httptest.NewRecorder()
	s.Handler().ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if recM.Code != http.StatusOK || recM.Header().Get(util.CoreIdentityHeader) != s.BinaryID || recM.Header().Get(util.DriverIdentityHeader) != s.BinaryID {
		t.Fatalf("/v1/models status=%d header=%q body=%s", recM.Code, recM.Header().Get(util.CoreIdentityHeader), recM.Body.String())
	}
}

func TestACPSeededGuardsEmptyDeltaSchemaAndRewindIntoSeed(t *testing.T) {
	origLimit := acpMaxPromptBytes
	acpMaxPromptBytes = 220
	t.Cleanup(func() { acpMaxPromptBytes = origLimit })

	logPath := filepath.Join(t.TempDir(), "rpc.log")
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	agy := fakeAgy(t, fmt.Sprintf(`
n=0
while IFS= read -r line; do
  printf '%%s\n' "$line" >> %q
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      n=$((n+1))
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s-%%d"}}\n' "$id" "$n"
      ;;
    *'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/fork"'*)
      n=$((n+1))
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s-fork-%%d"}}\n' "$id" "$n"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-%%s-%%d","content":{"type":"text","text":"ok"}}}}\n' "$sid" "$sid" "$n"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%%s","update":{"sessionUpdate":"usage_update","used":42000,"size":1000000}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":42000,"outputTokens":5}}}\n' "$id"
      ;;
  esac
done
`, logPath))

	s := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s.Close)

	// 1. All-seeded oversized tool_result turn must preserve tool attribution and
	//    wrap the active turn inside <latest_user_turn> (never "already completed").
	giantToolOut := strings.Repeat("output-line ", 30)
	msgsAllSeed := []map[string]any{
		{"role": "user", "content": "run lookup"},
		{"role": "assistant", "content": []map[string]any{
			{"type": "tool_use", "id": "tu_1", "name": "LookupPrice", "input": map[string]any{"sym": "BTC"}},
		}},
		{"role": "user", "content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "tu_1", "content": giantToolOut},
		}},
	}
	raw1, _ := json.Marshal(map[string]any{"model": "gemini-4-neon-medium", "messages": msgsAllSeed})
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(raw1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("all-seeded turn status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	// Verify cold-store count_tokens reflects real seeded usage (42000).
	sCold := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(sCold.Close)
	rawCT, _ := json.Marshal(map[string]any{
		"model":    "gemini-4-neon-medium",
		"messages": append(msgsAllSeed, map[string]any{"role": "assistant", "content": "ok"}),
	})
	recCT := httptest.NewRecorder()
	sCold.Handler().ServeHTTP(recCT, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bytes.NewReader(rawCT)))
	if recCT.Code != http.StatusOK || !strings.Contains(recCT.Body.String(), "42000") {
		t.Fatalf("cold-store count_tokens = %d %s, want 42000", recCT.Code, recCT.Body.String())
	}

	// 2. Rewinding BEFORE seedPrefixLen (e.g. prefixLen < seedPrefixLen) must go
	//    fresh rather than forking with zeroed seedLen.
	msgsRewind := []map[string]any{
		{"role": "user", "content": "run lookup"},
		{"role": "assistant", "content": "ok"},
		{"role": "user", "content": "short branch"},
	}
	rawRewind, _ := json.Marshal(map[string]any{"model": "gemini-4-neon-medium", "messages": msgsRewind})
	recRewind := httptest.NewRecorder()
	s.Handler().ServeHTTP(recRewind, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawRewind)))
	if recRewind.Code != http.StatusOK {
		t.Fatalf("rewind status=%d body=%s", recRewind.Code, recRewind.Body.String())
	}

	// 3. Schema-only request with empty substantive delta must NOT continue an
	//    existing session on formatting instructions alone; must go fresh.
	rawSchemaEmpty, _ := json.Marshal(map[string]any{
		"model": "gemini-4-neon-medium",
		"messages": []map[string]any{
			{"role": "user", "content": "run lookup"},
			{"role": "assistant", "content": "ok"},
			{"role": "user", "content": "short branch"},
			{"role": "assistant", "content": "ok"},
			{"role": "user", "content": ""},
		},
		"output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": map[string]any{"type": "object"}}},
	})
	recSchema := httptest.NewRecorder()
	s.Handler().ServeHTTP(recSchema, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawSchemaEmpty)))
	if recSchema.Code != http.StatusOK {
		t.Fatalf("schema-only empty delta status=%d body=%s", recSchema.Code, recSchema.Body.String())
	}

	// 4. Persisted seeded session must NOT resume on a worker lacking systemPrompt.append.
	noAppendLog := filepath.Join(t.TempDir(), "noappend.log")
	noAppendAgy := fakeAgy(t, fmt.Sprintf(`
while IFS= read -r line; do
  printf '%%s\n' "$line" >> %q
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}}}}}\n' "$id"
      ;;
    *'"method":"session/resume"'*)
      exit 99
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s-na"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`, noAppendLog))
	sNA := &Server{Agy: noAppendAgy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(sNA.Close)
	rawFollowUp, _ := json.Marshal(map[string]any{
		"model": "gemini-4-neon-medium",
		"messages": append(msgsAllSeed,
			map[string]any{"role": "assistant", "content": "ok"},
			map[string]any{"role": "user", "content": "follow up"},
		),
	})
	recNA := httptest.NewRecorder()
	sNA.Handler().ServeHTTP(recNA, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(rawFollowUp)))
	if recNA.Code != http.StatusBadRequest {
		t.Fatalf("seeded session on no-append worker must refuse resume and return 400 (>limit), got %d %s", recNA.Code, recNA.Body.String())
	}
	naLog, _ := os.ReadFile(noAppendLog)
	if strings.Contains(string(naLog), `"method":"session/resume"`) {
		t.Fatalf("no-append worker must never call session/resume on a seeded session:\n%s", naLog)
	}

	logRaw, _ := os.ReadFile(logPath)
	logStr := string(logRaw)
	var firstAppend string
	for _, l := range strings.Split(strings.TrimSpace(logStr), "\n") {
		if !strings.Contains(l, `"method":"session/new"`) {
			continue
		}
		var msg struct {
			Params struct {
				Meta struct {
					Antigravity struct {
						SystemPrompt struct {
							Append string `json:"append"`
						} `json:"systemPrompt"`
					} `json:"antigravity"`
				} `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(l), &msg) == nil && msg.Params.Meta.Antigravity.SystemPrompt.Append != "" {
			firstAppend = msg.Params.Meta.Antigravity.SystemPrompt.Append
			break
		}
	}
	if !strings.Contains(firstAppend, "<latest_user_turn>") || !strings.Contains(firstAppend, "[tool result LookupPrice tool_use_id=tu_1]") {
		t.Fatalf("all-seeded turn must wrap latest turn in <latest_user_turn> with tool name attribution, got:\n%s", firstAppend)
	}
	if strings.Contains(logStr, `"method":"session/fork"`) {
		t.Fatalf("rewinding into seeded prefix must go fresh, not fork:\n%s", logStr)
	}
	if strings.Count(logStr, `"method":"session/new"`) != 3 {
		t.Fatalf("expected 3 fresh sessions (all-seeded + rewind + schema-only empty delta), got:\n%s", logStr)
	}
}

func TestServeSelfRetiresWhenBridgeHandleSuperseded(t *testing.T) {
	origInterval, origGrace := supersededCheckInterval, supersededIdleGrace
	supersededCheckInterval = 15 * time.Millisecond
	supersededIdleGrace = 40 * time.Millisecond
	t.Cleanup(func() {
		supersededCheckInterval, supersededIdleGrace = origInterval, origGrace
	})

	root := t.TempDir()
	ownTmp := filepath.Join(root, "ccmorph-bridge-old")
	if err := os.MkdirAll(ownTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(root, ".agy.bridge")
	// Start with a FOREIGN bridge in stateFile (simulating slow boot before
	// AcquireBridge records ownTmp): Serve must NEVER self-retire before seeing
	// its own tmp recorded at least once.
	foreignTmp := filepath.Join(root, "ccmorph-bridge-prev")
	if err := os.WriteFile(stateFile, []byte("99 4099 k0 "+foreignTmp), 0o600); err != nil {
		t.Fatal(err)
	}
	agy := fakeAgy(t, `exit 0`)

	done := make(chan int, 1)
	go func() {
		done <- Serve([]string{"--port", "0", "--tmp", ownTmp, "--agy", agy, "--bridge-state", stateFile})
	}()

	select {
	case code := <-done:
		t.Fatalf("Serve self-retired before its own tmp was ever recorded: code=%d", code)
	case <-time.After(140 * time.Millisecond):
	}

	// Now AcquireBridge records ownTmp AND a session holds <ownTmp>/.holders.
	if err := os.WriteFile(stateFile, []byte("123 4100 k "+ownTmp), 0o600); err != nil {
		t.Fatal(err)
	}
	holderFile, err := os.OpenFile(util.BridgeHoldersPath(ownTmp), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(holderFile.Fd()), syscall.LOCK_SH); err != nil {
		holderFile.Close()
		t.Fatal(err)
	}
	defer holderFile.Close()
	// Let the watcher observe ownTmp. A loaded gate runs this package in five
	// variants at once, where the 15ms tick or even Serve's first turn can be
	// delayed past a 50ms window; the watcher must see its own state before the
	// supersession write or seenOwn stays false and it never retires.
	time.Sleep(time.Second)

	// Overwrite stateFile with a newer bridge's TMPDIR while holderFile is still
	// held: an idle held session must stay alive well past supersededIdleGrace!
	newTmp := filepath.Join(root, "ccmorph-bridge-new")
	if err := os.WriteFile(stateFile, []byte("456 4200 k2 "+newTmp), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		t.Fatalf("superseded Serve exited while per-bridge .holders lock was held: code=%d", code)
	case <-time.After(160 * time.Millisecond):
	}

	// Once the last holder releases .holders (or crashes), Serve self-retires
	// cleanly and removes its own scratch dir.
	holderFile.Close()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("superseded Serve exited with code %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("superseded Serve did not self-retire after holder released lock")
	}
	if _, err := os.Stat(ownTmp); !os.IsNotExist(err) {
		t.Fatalf("superseded Serve must remove its own scratch dir %s: err=%v", ownTmp, err)
	}
}

func TestACPOversizedToolFooterAndSeedDigestMismatch(t *testing.T) {
	origLimit := acpMaxPromptBytes
	acpMaxPromptBytes = 180
	t.Cleanup(func() { acpMaxPromptBytes = origLimit })

	logPath := filepath.Join(t.TempDir(), "rpc.log")
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	agy := fakeAgy(t, fmt.Sprintf(`
n=0
while IFS= read -r line; do
  printf '%%s\n' "$line" >> %q
  id=$(printf '%%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      n=$((n+1))
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"sessionId":"s-%%d"}}\n' "$id" "$n"
      ;;
    *'"method":"session/resume"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-%%s-%%d","content":{"type":"text","text":"done"}}}}\n' "$sid" "$sid" "$n"
      printf '{"jsonrpc":"2.0","id":%%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":500,"outputTokens":4}}}\n' "$id"
      ;;
  esac
done
`, logPath))

	s := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s.Close)

	// Large tool schema forces toolFooter itself > acpMaxPromptBytes (180 B).
	// Must succeed by moving toolFooter into systemPrompt.append instead of 400 loop.
	tools := []map[string]any{{
		"name":        "BigMCPTool",
		"description": strings.Repeat("detailed tool instructions ", 12),
		"input_schema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"arg": map[string]any{"type": "string"}},
		},
	}}
	req1, _ := json.Marshal(map[string]any{
		"model":    "gemini-4-neon-medium",
		"tools":    tools,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(req1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("oversized toolFooter fresh turn failed: status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Follow-up continue must also stay under acpMaxPromptBytes (not re-appending footer).
	req2, _ := json.Marshal(map[string]any{
		"model": "gemini-4-neon-medium",
		"tools": tools,
		"messages": []map[string]any{
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "done"},
			{"role": "user", "content": "next"},
		},
	})
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(req2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("oversized toolFooter continue turn failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// Tamper with seed_digest on disk to simulate a renderer change: a fresh
	// Server loading the store must NOT resume with drifted systemPrompt.append;
	// it must cleanly start fresh.
	rawStore, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var recs []persistedSessionRecord
	if err := json.Unmarshal(rawStore, &recs); err != nil || len(recs) == 0 {
		t.Fatalf("unexpected store: %s (%v)", rawStore, err)
	}
	if !recs[0].SeedFooter || recs[0].SeedDigest == "" {
		t.Fatalf("expected seed_footer=true and non-empty seed_digest, got %+v", recs[0])
	}
	recs[0].SeedDigest = strings.Repeat("0", 64)
	patched, _ := json.Marshal(recs)
	if err := os.WriteFile(storePath, patched, 0o600); err != nil {
		t.Fatal(err)
	}

	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s2.Close)
	req3, _ := json.Marshal(map[string]any{
		"model": "gemini-4-neon-medium",
		"tools": tools,
		"messages": []map[string]any{
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "done"},
			{"role": "user", "content": "next"},
			{"role": "assistant", "content": "done"},
			{"role": "user", "content": "after restart"},
		},
	})
	rec3 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(req3)))
	if rec3.Code != http.StatusOK {
		t.Fatalf("seed_digest mismatch fallback failed: status=%d body=%s", rec3.Code, rec3.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	if strings.Contains(string(logRaw), `"method":"session/resume"`) {
		t.Fatalf("mismatched seed_digest must fall back to fresh, never resume:\n%s", logRaw)
	}
	if strings.Count(string(logRaw), `"method":"session/new"`) != 2 {
		t.Fatalf("expected 2 session/new calls (initial + digest-mismatch fresh), got:\n%s", logRaw)
	}
}

// TestACPSeededHistoryKeepsProseCallsAndTagInstruction: seeded transcripts are
// historical records, so completed tool calls stay in the "[tool call ...]"
// prose form and the preamble tells the model those lines are never
// invocations; only the active XML tool block invokes a tool now. The same
// rendering must survive a cold restart byte for byte.
func TestACPSeededHistoryKeepsProseCallsAndTagInstruction(t *testing.T) {
	origLimit := acpMaxPromptBytes
	acpMaxPromptBytes = 120
	t.Cleanup(func() { acpMaxPromptBytes = origLimit })

	agy, logPath, _ := fullCapACPAgy(t, "")
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	s := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s.Close)

	tools := `[{"name":"Lookup","description":"Look up a symbol","input_schema":{"type":"object","properties":{"sym":{"type":"string"}}}}]`
	prior := strings.Repeat("prior context ", 12) + "prior end"
	priorTurn := fmt.Sprintf(`[
		{"role":"user","content":%q},
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Lookup","input":{"sym":"BTC"}}]},
		{"role":"user","content":"small latest"}
	]`, prior)
	send := func(t *testing.T, messages string) {
		t.Helper()
		body := fmt.Sprintf(`{"model":"adapter-test-model","system":"SYS_XML","tools":%s,"messages":%s}`, tools, messages)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	send(t, priorTurn)

	newLines := acpLogLines(t, logPath, "session/new")
	if len(newLines) != 1 {
		t.Fatalf("session/new count = %d, want 1", len(newLines))
	}
	seededAppend := acpLineAppend(t, newLines[0])
	if !strings.Contains(seededAppend, "it is not an invocation") || !strings.Contains(seededAppend, "emit only the active XML tool-call block") {
		t.Fatalf("seeded append must state that prose calls are history and XML tags are for new invocations:\n%s", seededAppend)
	}
	transcriptAt := strings.Index(seededAppend, "<prior_conversation_transcript>")
	if transcriptAt < 0 {
		t.Fatalf("seeded append missing prior transcript:\n%s", seededAppend)
	}
	transcript := seededAppend[transcriptAt:]
	transcriptEnd := strings.Index(transcript, "</prior_conversation_transcript>")
	if transcriptEnd >= 0 {
		transcript = transcript[:transcriptEnd]
	}
	for _, want := range []string{prior, `[tool call Lookup id=tu_1 {"sym":"BTC"}]`} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("seeded transcript missing historical record %q:\n%s", want, transcript)
		}
	}
	if strings.Contains(transcript, "</ccmorph_tool_call_") {
		t.Fatalf("seeded history must never render the live XML invocation form:\n%s", transcript)
	}
	prompts := acpLogLines(t, logPath, "session/prompt")
	if len(prompts) != 1 || strings.Contains(acpLinePromptText(t, prompts[0]), prior) {
		t.Fatalf("first prompt must carry only the latest turn, got:\n%s", prompts)
	}

	// Warm continuation after the seeded turn keeps the same session.
	send(t, fmt.Sprintf(`[
		{"role":"user","content":%q},
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Lookup","input":{"sym":"BTC"}}]},
		{"role":"user","content":"small latest"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"next"}
	]`, prior))
	prompts = acpLogLines(t, logPath, "session/prompt")
	if len(prompts) != 2 {
		t.Fatalf("session/prompt count = %d, want 2", len(prompts))
	}
	if next := acpLinePromptText(t, prompts[1]); strings.Contains(next, "[tool call") || strings.Contains(next, prior) || !strings.Contains(next, "next") {
		t.Fatalf("continuation prompt unexpected:\n%s", next)
	}

	// Cold restart must resume with the exact same seeded append.
	s.Close()
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s2.Close)
	rec := httptest.NewRecorder()
	body := fmt.Sprintf(`{"model":"adapter-test-model","system":"SYS_XML","tools":%s,"messages":[
		{"role":"user","content":%q},
		{"role":"assistant","content":[{"type":"tool_use","id":"tu_1","name":"Lookup","input":{"sym":"BTC"}}]},
		{"role":"user","content":"small latest"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"next"},
		{"role":"assistant","content":"reply-2"},
		{"role":"user","content":"after restart"}
	]}`, tools, prior)
	s2.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("cold resume status=%d body=%s", rec.Code, rec.Body.String())
	}
	resumes := acpLogLines(t, logPath, "session/resume")
	if len(resumes) != 1 {
		t.Fatalf("session/resume count = %d, want 1", len(resumes))
	}
	if got := acpLineAppend(t, resumes[0]); got != seededAppend {
		t.Fatalf("cold resume systemPrompt.append drifted from the seeded append:\ngot:  %q\nwant: %q", got, seededAppend)
	}
}

// TestACPSeedDigestStableAcrossToolGrowth: ToolSearch grows the tool set
// monotonically, which regenerates the tool preamble and footer. A seeded
// session must cold-resume after that growth; a digest over either would send
// it fresh while warm continue keeps working, splitting the two paths. The cap
// stays above the added-tool delta so the continue path is not rejected.
func TestACPSeedDigestStableAcrossToolGrowth(t *testing.T) {
	origLimit := acpMaxPromptBytes
	acpMaxPromptBytes = 512
	t.Cleanup(func() { acpMaxPromptBytes = origLimit })

	agy, logPath, _ := fullCapACPAgy(t, "")
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	s1 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s1.Close)

	// Many long tool names force the reminder footer over the cap while each
	// tool's own JSON stays small enough in systemPrompt.append.
	var tools []any
	for i := 0; i < 30; i++ {
		tools = append(tools, map[string]any{
			"name":         fmt.Sprintf("ClientToolWithLongName_%02d", i),
			"description":  "small schema",
			"input_schema": map[string]any{"type": "object"},
		})
	}
	req1, _ := json.Marshal(map[string]any{
		"model":    "adapter-test-model",
		"tools":    tools,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	rec1 := httptest.NewRecorder()
	s1.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(req1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("seed turn status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	rawStore, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var recs []persistedSessionRecord
	if err := json.Unmarshal(rawStore, &recs); err != nil || len(recs) == 0 {
		t.Fatalf("unexpected store: %s (%v)", rawStore, err)
	}
	if !recs[0].SeedFooter || recs[0].SeedDigest == "" || recs[0].SeedVersion != acpSeedFormatVersion {
		t.Fatalf("expected a versioned seeded record with footer and digest, got %+v", recs[0])
	}
	s1.Close()

	addedTool := map[string]any{
		"name":         "AddedTool",
		"description":  "unlocked later by ToolSearch",
		"input_schema": map[string]any{"type": "object"},
	}
	req2, _ := json.Marshal(map[string]any{
		"model": "adapter-test-model",
		"tools": append(tools, addedTool),
		"messages": []map[string]any{
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": "reply-1"},
			{"role": "user", "content": "next"},
		},
	})
	s2 := &Server{Agy: agy, WorkDir: t.TempDir(), SessionStorePath: storePath}
	t.Cleanup(s2.Close)
	rec2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(req2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("cold resume after tool growth status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if resumes := acpLogLines(t, logPath, "session/resume"); len(resumes) != 1 {
		raw, _ := os.ReadFile(logPath)
		t.Fatalf("session/resume count = %d, want 1 (cold resume must survive tool growth):\n%s", len(resumes), raw)
	}
	if news := acpLogLines(t, logPath, "session/new"); len(news) != 1 {
		raw, _ := os.ReadFile(logPath)
		t.Fatalf("session/new count = %d, want 1 (no fresh fallback after tool growth):\n%s", len(news), raw)
	}
	resumeAppend := acpLineAppend(t, acpLogLines(t, logPath, "session/resume")[0])
	for _, want := range []string{"ClientToolWithLongName_00", "AddedTool"} {
		if !strings.Contains(resumeAppend, want) {
			t.Fatalf("resume append missing grown tool %q:\n%s", want, resumeAppend)
		}
	}
	for _, prompt := range acpLogLines(t, logPath, "session/prompt") {
		if text := acpLinePromptText(t, prompt); len(text) > acpMaxPromptBytes {
			t.Fatalf("session/prompt exceeded cap after tool growth (%d > %d)", len(text), acpMaxPromptBytes)
		}
	}
}

// TestACPWarmContinueVerifiesModelFingerprint: a loaded session is trusted only
// while its recorded model fingerprint matches the request; a stale in-process
// record must re-apply the model instead of answering under the wrong one.
func TestACPWarmContinueVerifiesModelFingerprint(t *testing.T) {
	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	send := func(t *testing.T, messages string) {
		t.Helper()
		body := `{"model":"adapter-test-model","system":"SYS_FP","messages":` + messages + `}`
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	send(t, `[{"role":"user","content":"U1"}]`)

	s.pool.mu.Lock()
	c := s.pool.client
	s.pool.mu.Unlock()
	if c == nil {
		t.Fatal("no pooled ACP client after turn 1")
	}
	s.pool.store.mu.Lock()
	sid := s.pool.store.entries[0].sessionID
	s.pool.store.mu.Unlock()
	// Simulate a stale in-process record: the session is loaded, but under a
	// different model fingerprint than the request that will continue it.
	c.markLoaded(sid, sha256.Sum256([]byte("stale-model-fingerprint")))

	send(t, `[
		{"role":"user","content":"U1"},
		{"role":"assistant","content":"reply-1"},
		{"role":"user","content":"U2"}
	]`)
	want := acpSessionFingerprint("adapter-test-model", "", "SYS_FP")
	if got, ok := c.loadedFingerprint(sid); !ok || got != want {
		t.Fatalf("loaded fingerprint after continue = %x (present=%v), want %x", got, ok, want)
	}
	if setModels := acpLogLines(t, logPath, "session/set_model"); len(setModels) != 2 {
		t.Fatalf("session/set_model count = %d, want 2 (fresh + verified continue)", len(setModels))
	}
	if news := acpLogLines(t, logPath, "session/new"); len(news) != 1 {
		t.Fatalf("session/new count = %d, want 1 (continue must stay on the loaded session)", len(news))
	}
}

// probeAGYScript is a fake `agy acp --stdio` that reproduces agy 1.5.30's
// silent single-prompt truncation: a session/prompt whose JSON-RPC line exceeds
// $AGY_TEST_PROBE_AGY_CAP bytes (the real cap is ~191.5 KB of prompt text) is answered
// with a "<truncated N bytes>" message and the fixed $AGY_TEST_PROBE_AGY_TRUNC_TOKENS
// usage agy reports once it truncates. Every other prompt is served whole, and
// the reported usage is the byte count of everything the fake received for that
// session (its systemPrompt.append plus every prompt, divided by four), so the
// test can prove both the served context length and the reported token count
// cover the whole request.
const probeAGYScript = `dir="$AGY_TEST_PROBE_AGY_DIR"
n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$dir/rpc.log"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*|*'"method":"session/fork"'*)
      n=$((n+1))
      sid="probe-session-$n"
      printf '%s\n' "$line" | wc -c | tr -d ' ' > "$dir/$sid.bytes"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"%s"}}\n' "$id" "$sid"
      ;;
    *'"method":"session/resume"'*|*'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*|*'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      plen=$(printf '%s\n' "$line" | wc -c | tr -d ' ')
      if [ "$plen" -gt "$AGY_TEST_PROBE_AGY_CAP" ]; then
        printf 'truncated' > "$dir/truncated"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-%s","content":{"type":"text","text":"reply <truncated %s bytes>"}}}}\n' "$sid" "$sid" "$plen"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":%s,"outputTokens":4}}}\n' "$id" "$AGY_TEST_PROBE_AGY_TRUNC_TOKENS"
      else
        total=0
        [ -f "$dir/$sid.bytes" ] && total=$(cat "$dir/$sid.bytes" | tr -d ' ')
        total=$((total + plen))
        printf '%s\n' "$total" > "$dir/$sid.bytes"
        toks=$(( (total + 3) / 4 ))
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","messageId":"m-%s","content":{"type":"text","text":"reply-OK"}}}}\n' "$sid" "$sid"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":%s,"outputTokens":4}}}\n' "$id" "$toks"
      fi
      ;;
  esac
done`

// TestACPRequestedVersusServedContextLengthAndTokenCount is the probe for
// GH-1496. agy 1.5.30 silently replaces any single ACP session/prompt above
// ~191.5 KB with "<truncated N bytes>" and reports a fixed ~62K tokens, which
// hid context growth from Claude Code's 80% auto-compact and left long agy
// sessions looping. The v0.6.21 fix (#1487) seeds an oversized turn into
// _meta.antigravity.systemPrompt.append. This test feeds turns far above the
// cap to a fake agy that reproduces that truncation, and requires the adapter
// to serve the whole requested context and report the whole served token count
// on the first turn and on the next turn of the same seeded session.
func TestACPRequestedVersusServedContextLengthAndTokenCount(t *testing.T) {
	const (
		agyPromptCapBytes  = 191*1024 + 512 // agy 1.5.30's silent single-prompt cap (~191.5 KB)
		agyTruncatedTokens = 62000          // the usage agy reports once it truncates
		model              = "gemini-4-neon-medium"
	)
	big := "HEAD_CANARY " + strings.Repeat("payload word ", 20000) +
		"MIDDLE_CANARY " + strings.Repeat("payload word ", 20000) + "TAIL_CANARY"
	if len(big) <= agyPromptCapBytes || len(big) <= acpMaxPromptBytes {
		t.Fatalf("probe input %d bytes must exceed both agy's cap (%d) and acpMaxPromptBytes (%d)", len(big), agyPromptCapBytes, acpMaxPromptBytes)
	}

	// newProbeServer starts one fake agy (and its request log) for a test case.
	newProbeServer := func(t *testing.T) (*Server, string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("AGY_TEST_PROBE_AGY_DIR", dir)
		t.Setenv("AGY_TEST_PROBE_AGY_CAP", strconv.Itoa(agyPromptCapBytes))
		t.Setenv("AGY_TEST_PROBE_AGY_TRUNC_TOKENS", strconv.Itoa(agyTruncatedTokens))
		s := &Server{Agy: fakeAgy(t, probeAGYScript), WorkDir: t.TempDir()}
		t.Cleanup(s.Close)
		return s, dir
	}
	bodyOf := func(t *testing.T, messages []map[string]any) []byte {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"model": model, "messages": messages})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	post := func(t *testing.T, s *Server, path string, body []byte) (int, []byte) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body)))
		return rec.Code, rec.Body.Bytes()
	}
	type reply struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens int `json:"input_tokens"`
		} `json:"usage"`
	}
	replyText := func(t *testing.T, raw []byte) string {
		t.Helper()
		var msg reply
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("response is not Anthropic JSON: %v (%s)", err, raw)
		}
		if len(msg.Content) != 1 {
			t.Fatalf("response content = %+v", msg.Content)
		}
		return msg.Content[0].Text
	}
	// requestedCount is what Claude Code's compaction decision reads: the
	// count_tokens probe over the same request.
	requestedCount := func(t *testing.T, s *Server, body []byte) int {
		t.Helper()
		code, raw := post(t, s, "/v1/messages/count_tokens", body)
		if code != http.StatusOK {
			t.Fatalf("count_tokens status=%d body=%s", code, raw)
		}
		var ct struct {
			InputTokens int `json:"input_tokens"`
		}
		if err := json.Unmarshal(raw, &ct); err != nil || ct.InputTokens < 1 {
			t.Fatalf("count_tokens = %d (%v): %s", ct.InputTokens, err, raw)
		}
		return ct.InputTokens
	}

	type probeRPC struct {
		Method string `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			Prompt    []struct {
				Text string `json:"text"`
			} `json:"prompt"`
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	type servedLog struct {
		appends       []string
		prompts       []string
		sessionBytes  map[string]int
		sessionTokens int // tokens the fake reported for the last prompt
		newCount      int
	}
	readServed := func(t *testing.T, dir string) servedLog {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "rpc.log"))
		if err != nil {
			t.Fatalf("read fake agy request log: %v", err)
		}
		out := servedLog{sessionBytes: map[string]int{}}
		n := 0
		for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
			var r probeRPC
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("fake agy logged a non-JSON request: %v", err)
			}
			switch r.Method {
			case "session/new", "session/fork":
				n++
				sid := fmt.Sprintf("probe-session-%d", n)
				out.sessionBytes[sid] = len(line) + 1
				out.appends = append(out.appends, r.Params.Meta.Antigravity.SystemPrompt.Append)
				if r.Method == "session/new" {
					out.newCount++
				}
			case "session/resume":
				out.appends = append(out.appends, r.Params.Meta.Antigravity.SystemPrompt.Append)
			case "session/prompt":
				// The fake counts the whole JSON-RPC line, as wc -c does.
				out.sessionBytes[r.Params.SessionID] += len(line) + 1
				out.sessionTokens = (out.sessionBytes[r.Params.SessionID] + 3) / 4
				for _, b := range r.Params.Prompt {
					out.prompts = append(out.prompts, b.Text)
				}
			}
		}
		return out
	}
	// checkServed asserts the adapter never handed agy a prompt over its own
	// cap and that the whole requested content reached agy across its
	// systemPrompt.append and prompts.
	checkServed := func(t *testing.T, pl servedLog, canaries []string, seedMustContain string, wantPrompts int) {
		t.Helper()
		if len(pl.prompts) != wantPrompts {
			t.Fatalf("fake agy saw %d session/prompt turn(s), want %d", len(pl.prompts), wantPrompts)
		}
		served := strings.Join(pl.appends, "\n")
		for i, p := range pl.prompts {
			if len(p) > acpMaxPromptBytes {
				t.Fatalf("session/prompt #%d is %d bytes, over acpMaxPromptBytes %d", i, len(p), acpMaxPromptBytes)
			}
			if strings.Contains(p, "<truncated") {
				t.Fatalf("session/prompt #%d carries a truncation marker", i)
			}
			served += "\n" + p
		}
		for _, c := range canaries {
			if !strings.Contains(served, c) {
				t.Fatalf("requested content %q never reached agy; served %d bytes", c, len(served))
			}
		}
		if seedMustContain != "" && !strings.Contains(strings.Join(pl.appends, "\n"), seedMustContain) {
			t.Fatalf("oversized turn was not seeded whole into systemPrompt.append (%d append bytes)", len(strings.Join(pl.appends, "\n")))
		}
	}
	// checkNotTruncated reads the fake's own witness that it never had to
	// truncate a session/prompt.
	checkNotTruncated := func(t *testing.T, dir string) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(dir, "truncated")); err == nil {
			t.Fatalf("agy truncated a session/prompt the adapter sent")
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat truncation witness: %v", err)
		}
	}

	t.Run("oversized history is seeded and the whole context is served", func(t *testing.T) {
		s, dir := newProbeServer(t)
		messages := []map[string]any{
			{"role": "user", "content": big},
			{"role": "assistant", "content": "acknowledged"},
			{"role": "user", "content": "LATEST_TURN_CANARY"},
		}
		body := bodyOf(t, messages)
		requested := requestedCount(t, s, body)
		code, raw := post(t, s, "/v1/messages", body)
		if code != http.StatusOK {
			t.Fatalf("messages status=%d body=%s", code, raw)
		}
		if text := replyText(t, raw); text != "reply-OK" {
			t.Fatalf("served reply = %q, want reply-OK (an agy truncation must surface here)", text)
		}
		checkNotTruncated(t, dir)
		pl := readServed(t, dir)
		checkServed(t, pl, []string{"HEAD_CANARY", "MIDDLE_CANARY", "TAIL_CANARY", "LATEST_TURN_CANARY"}, big, 1)
		if pl.newCount != 1 {
			t.Fatalf("session/new count = %d, want 1 seeded fresh session", pl.newCount)
		}
		var msg reply
		_ = json.Unmarshal(raw, &msg)
		if msg.Usage.InputTokens != pl.sessionTokens {
			t.Fatalf("reported input tokens = %d, want the full served count %d", msg.Usage.InputTokens, pl.sessionTokens)
		}
		if msg.Usage.InputTokens <= agyTruncatedTokens {
			t.Fatalf("reported input tokens = %d, still agy's truncated constant %d", msg.Usage.InputTokens, agyTruncatedTokens)
		}
		if served := msg.Usage.InputTokens - requested; served < -requested/50 || served > requested/50 {
			t.Fatalf("reported %d served tokens vs %d requested tokens (count_tokens) disagree by more than 2%%", msg.Usage.InputTokens, requested)
		}
		t.Logf("requested count_tokens=%d reported served input_tokens=%d", requested, msg.Usage.InputTokens)
	})

	t.Run("oversized single turn is seeded whole", func(t *testing.T) {
		s, dir := newProbeServer(t)
		body := bodyOf(t, []map[string]any{{"role": "user", "content": big}})
		requested := requestedCount(t, s, body)
		code, raw := post(t, s, "/v1/messages", body)
		if code != http.StatusOK {
			t.Fatalf("messages status=%d body=%s", code, raw)
		}
		if text := replyText(t, raw); text != "reply-OK" {
			t.Fatalf("served reply = %q, want reply-OK (an agy truncation must surface here)", text)
		}
		checkNotTruncated(t, dir)
		pl := readServed(t, dir)
		checkServed(t, pl, []string{"HEAD_CANARY", "MIDDLE_CANARY", "TAIL_CANARY"}, big, 1)
		var msg reply
		_ = json.Unmarshal(raw, &msg)
		if msg.Usage.InputTokens != pl.sessionTokens {
			t.Fatalf("reported input tokens = %d, want the full served count %d", msg.Usage.InputTokens, pl.sessionTokens)
		}
		if msg.Usage.InputTokens <= agyTruncatedTokens {
			t.Fatalf("reported input tokens = %d, still agy's truncated constant %d", msg.Usage.InputTokens, agyTruncatedTokens)
		}
		if served := msg.Usage.InputTokens - requested; served < -requested/50 || served > requested/50 {
			t.Fatalf("reported %d served tokens vs %d requested tokens (count_tokens) disagree by more than 2%%", msg.Usage.InputTokens, requested)
		}
		t.Logf("requested count_tokens=%d reported served input_tokens=%d", requested, msg.Usage.InputTokens)
	})

	t.Run("a seeded session reports growing context on its next turn", func(t *testing.T) {
		s, dir := newProbeServer(t)
		first := []map[string]any{
			{"role": "user", "content": big},
			{"role": "assistant", "content": "acknowledged"},
			{"role": "user", "content": "LATEST_TURN_CANARY"},
		}
		body1 := bodyOf(t, first)
		code, raw1 := post(t, s, "/v1/messages", body1)
		if code != http.StatusOK {
			t.Fatalf("turn 1 status=%d body=%s", code, raw1)
		}
		if text := replyText(t, raw1); text != "reply-OK" {
			t.Fatalf("turn 1 reply = %q, want reply-OK", text)
		}
		var turn1 reply
		_ = json.Unmarshal(raw1, &turn1)
		second := append(append([]map[string]any{}, first...),
			map[string]any{"role": "assistant", "content": "reply-OK"},
			map[string]any{"role": "user", "content": "FOLLOW_UP_CANARY"},
		)
		body2 := bodyOf(t, second)
		requested := requestedCount(t, s, body2)
		code, raw2 := post(t, s, "/v1/messages", body2)
		if code != http.StatusOK {
			t.Fatalf("turn 2 status=%d body=%s", code, raw2)
		}
		if text := replyText(t, raw2); text != "reply-OK" {
			t.Fatalf("turn 2 reply = %q, want reply-OK", text)
		}
		checkNotTruncated(t, dir)
		pl := readServed(t, dir)
		checkServed(t, pl, []string{"HEAD_CANARY", "MIDDLE_CANARY", "TAIL_CANARY", "LATEST_TURN_CANARY", "FOLLOW_UP_CANARY"}, big, 2)
		if pl.newCount != 1 {
			t.Fatalf("session/new count = %d after a normal continuation, want 1", pl.newCount)
		}
		var turn2 reply
		_ = json.Unmarshal(raw2, &turn2)
		if turn2.Usage.InputTokens != pl.sessionTokens {
			t.Fatalf("turn 2 reported %d input tokens, want the full served count %d", turn2.Usage.InputTokens, pl.sessionTokens)
		}
		if turn2.Usage.InputTokens <= turn1.Usage.InputTokens {
			t.Fatalf("context growth is hidden: turn 2 reports %d tokens, turn 1 reported %d", turn2.Usage.InputTokens, turn1.Usage.InputTokens)
		}
		if served := turn2.Usage.InputTokens - requested; served < -requested/50 || served > requested/50 {
			t.Fatalf("turn 2 reported %d served tokens vs %d requested tokens (count_tokens) disagree by more than 2%%", turn2.Usage.InputTokens, requested)
		}
		t.Logf("turn 2 requested count_tokens=%d reported served input_tokens=%d (turn 1 reported %d)", requested, turn2.Usage.InputTokens, turn1.Usage.InputTokens)
	})

	t.Run("a turn under the cap is served directly", func(t *testing.T) {
		s, dir := newProbeServer(t)
		body := bodyOf(t, []map[string]any{{"role": "user", "content": "SMALL_TURN_CANARY"}})
		requested := requestedCount(t, s, body)
		code, raw := post(t, s, "/v1/messages", body)
		if code != http.StatusOK {
			t.Fatalf("messages status=%d body=%s", code, raw)
		}
		if text := replyText(t, raw); text != "reply-OK" {
			t.Fatalf("served reply = %q, want reply-OK", text)
		}
		checkNotTruncated(t, dir)
		pl := readServed(t, dir)
		checkServed(t, pl, []string{"SMALL_TURN_CANARY"}, "", 1)
		if joined := strings.Join(pl.appends, ""); joined != "" {
			t.Fatalf("a turn under the cap was seeded into systemPrompt.append: %q", joined)
		}
		if pl.prompts[0] != "SMALL_TURN_CANARY" {
			t.Fatalf("small turn served as %q, want it verbatim", pl.prompts[0])
		}
		var msg reply
		_ = json.Unmarshal(raw, &msg)
		if msg.Usage.InputTokens != pl.sessionTokens {
			t.Fatalf("reported input tokens = %d, want the full served count %d", msg.Usage.InputTokens, pl.sessionTokens)
		}
		if requested < 1 {
			t.Fatalf("count_tokens = %d", requested)
		}
	})
}

// GH-1550: agy-serve resolved workDir once at startup. When its scratch dir
// vanished (the bridge sweep reaped a live agy bridge's --tmp dir), every
// fresh ACP start failed at fork/exec with cmd.Dir missing and every turn
// answered 502. The workDir is recreated before starting agy, and a warm ACP
// worker whose cwd was removed is retired for a fresh one.
func TestRunRecreatesVanishedWorkDir(t *testing.T) {
	agy, _ := fakeACPAgy(t)
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	s := &Server{Agy: agy, WorkDir: workDir}
	t.Cleanup(s.Close)
	turn := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)))
		return rec
	}
	if rec := turn(); rec.Code != http.StatusOK {
		t.Fatalf("turn with missing workDir: status %d body %s", rec.Code, rec.Body.String())
	}
	if fi, err := os.Stat(workDir); err != nil || !fi.IsDir() {
		t.Fatalf("workDir was not recreated: stat=%v err=%v", fi, err)
	}
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	if rec := turn(); rec.Code != http.StatusOK {
		t.Fatalf("turn after scratch dir removed: status %d body %s", rec.Code, rec.Body.String())
	}
	if fi, err := os.Stat(workDir); err != nil || !fi.IsDir() {
		t.Fatalf("workDir was not recreated after removal: stat=%v err=%v", fi, err)
	}
}
