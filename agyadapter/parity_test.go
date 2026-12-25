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
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNormalizeACPUsage(t *testing.T) {
	cases := []struct {
		name                            string
		u                               acpUsage
		used                            int
		wantIn, wantOut, wantCR, wantCW int
		wantThought                     int
	}{
		{
			name:        "overlapping_input_and_separate_thought",
			u:           acpUsage{InputTokens: 1200, OutputTokens: 50, CachedReadTokens: 1000, CachedWriteTokens: 100, ThoughtTokens: 200},
			wantIn:      100,
			wantOut:     250,
			wantCR:      1000,
			wantCW:      100,
			wantThought: 200,
		},
		{
			name:        "used_tokens_fills_zero_raw_input",
			u:           acpUsage{InputTokens: 0, OutputTokens: 20, CachedReadTokens: 800, ThoughtTokens: 30},
			used:        1050,
			wantIn:      200,
			wantOut:     50,
			wantCR:      800,
			wantThought: 30,
		},
		{
			name:        "output_already_includes_thought_no_double_count",
			u:           acpUsage{InputTokens: 100, OutputTokens: 250, ThoughtTokens: 200},
			used:        350,
			wantIn:      100,
			wantOut:     250,
			wantThought: 200,
		},
		{
			name:        "non_overlapping_input_smaller_than_cached",
			u:           acpUsage{InputTokens: 50, OutputTokens: 10, CachedReadTokens: 100},
			wantIn:      50,
			wantOut:     10,
			wantCR:      100,
			wantThought: 0,
		},
		{
			name:        "used_tokens_confirms_non_overlapping_raw_input",
			u:           acpUsage{InputTokens: 200, OutputTokens: 40, CachedReadTokens: 100},
			used:        340,
			wantIn:      200,
			wantOut:     40,
			wantCR:      100,
			wantThought: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, out, cr, cw, th := normalizeACPUsage(tc.u, tc.used)
			if in != tc.wantIn || out != tc.wantOut || cr != tc.wantCR || cw != tc.wantCW || th != tc.wantThought {
				t.Fatalf("normalizeACPUsage(%+v, %d) = (in=%d out=%d cr=%d cw=%d th=%d), want (%d %d %d %d %d)",
					tc.u, tc.used, in, out, cr, cw, th, tc.wantIn, tc.wantOut, tc.wantCR, tc.wantCW, tc.wantThought)
			}
		})
	}
}

func TestACPSiblingCancelDoesNotKillConcurrentTurn(t *testing.T) {
	dir := t.TempDir()
	startsPath := filepath.Join(dir, "starts")
	logPath := filepath.Join(dir, "acp.jsonl")
	t.Setenv("AGY_TEST_SIB_STARTS", startsPath)
	t.Setenv("AGY_TEST_SIB_LOG", logPath)

	// Fake agy supports concurrent turns: turn containing "SLOW_CANCEL" waits
	// past acpCancelGrace (500ms) before replying (simulating a hung cancel),
	// while "FAST_SIBLING" replies at 0.7s on the same multiplexed process.
	script := `echo 1 >> "$AGY_TEST_SIB_STARTS"
sess_n=0
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_SIB_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{},"fork":{}},"_meta":{"antigravity":{"systemPromptAppend":true}}}}}\n' "$id"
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
      case "$line" in
        *SLOW_CANCEL*)
          (
            sleep 0.9
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$id"
          ) &
          ;;
        *)
          (
            sleep 0.75
            printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"sibling-ok"}}}}\n' "$sid"
            printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4}}}\n' "$id"
          ) &
          ;;
      esac
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)
	s.Prewarm(context.Background())

	var wg sync.WaitGroup
	wg.Add(2)

	ctx1, cancel1 := context.WithCancel(context.Background())
	var code1 int
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"model-alpha","messages":[{"role":"user","content":"SLOW_CANCEL"}]}`)).WithContext(ctx1)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		code1 = rec.Code
	}()

	var rec2 *httptest.ResponseRecorder
	go func() {
		defer wg.Done()
		time.Sleep(50 * time.Millisecond)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages",
			strings.NewReader(`{"model":"model-alpha","messages":[{"role":"user","content":"FAST_SIBLING"}]}`))
		rec2 = httptest.NewRecorder()
		s.Handler().ServeHTTP(rec2, req)
	}()

	time.Sleep(120 * time.Millisecond)
	cancel1()
	wg.Wait()

	if code1 == http.StatusOK {
		t.Fatalf("cancelled turn unexpectedly returned 200")
	}
	if rec2 == nil || rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "sibling-ok") {
		t.Fatalf("concurrent sibling turn failed: status=%v body=%v", rec2.Code, rec2.Body.String())
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if n := len(strings.Split(strings.TrimSpace(string(startsRaw)), "\n")); n != 1 {
		t.Fatalf("agy spawned %d times, want 1 (sibling cancel must not kill shared worker)", n)
	}
	// Give the async detached drain a moment to issue session/close after the late reply.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		logRaw, _ := os.ReadFile(logPath)
		if strings.Contains(string(logRaw), `"method":"session/close"`) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	logRaw, _ := os.ReadFile(logPath)
	t.Fatalf("expected async session/close for detached cancelled turn:\n%s", logRaw)
}

func TestACPBootTimeoutBoundsPrewarmAndAcquire(t *testing.T) {
	origBoot := acpBootTimeout
	acpBootTimeout = 150 * time.Millisecond
	t.Cleanup(func() { acpBootTimeout = origBoot })

	// Fake agy never replies to initialize.
	hungAgy := fakeAgy(t, `while IFS= read -r _; do sleep 5; done`)
	s := &Server{Agy: hungAgy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	start := time.Now()
	s.Prewarm(context.Background())
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Prewarm took %v, want bounded by acpBootTimeout", elapsed)
	}

	start = time.Now()
	_, _, err := s.pool.acquire(context.Background(), hungAgy, s.WorkDir, nil)
	if err == nil {
		t.Fatal("expected acquire to time out on hung initialize")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("acquire took %v, want bounded by acpBootTimeout", elapsed)
	}
}

func TestACPSeededToolChoiceDoesNotStickAcrossTurns(t *testing.T) {
	origCap := acpMaxPromptBytes
	// Small cap forces seeding (with static toolFooter moved to systemPrompt.append).
	acpMaxPromptBytes = 320
	t.Cleanup(func() { acpMaxPromptBytes = origCap })

	agy, logPath, _ := fullCapACPAgy(t, "")
	var pathBuf bytes.Buffer
	s := &Server{Agy: agy, WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

	toolsJSON := `[{"name":"Read","description":"Read a file from disk with full path support and extra description padding to ensure the static tool footer exceeds the tiny test prompt cap","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	longMsg := strings.Repeat("history ", 40)
	b1 := fmt.Sprintf(`{"model":"model-alpha","tools":%s,"tool_choice":{"type":"any"},"messages":[{"role":"user","content":%q},{"role":"assistant","content":"ack"},{"role":"user","content":"turn one"}]}`, toolsJSON, longMsg)
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	b2 := fmt.Sprintf(`{"model":"model-alpha","tools":%s,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":%q},{"role":"assistant","content":"ack"},{"role":"user","content":"turn one"},{"role":"assistant","content":"reply-1"},{"role":"user","content":"turn two"}]}`, toolsJSON, longMsg)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	logRaw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var newAppends, prompts []string
	for _, line := range strings.Split(strings.TrimSpace(string(logRaw)), "\n") {
		if strings.Contains(line, `"method":"session/new"`) {
			newAppends = append(newAppends, acpLineAppend(t, line))
		}
		if strings.Contains(line, `"method":"session/prompt"`) {
			prompts = append(prompts, acpLinePromptText(t, line))
		}
	}
	if len(newAppends) != 1 || len(prompts) != 2 {
		t.Fatalf("expected 1 session/new and 2 session/prompt, got %d and %d (paths=%q)", len(newAppends), len(prompts), pathBuf.String())
	}
	if strings.Contains(newAppends[0], "REQUIRED") {
		t.Fatalf("per-turn toolChoiceNote leaked into seeded systemPrompt.append:\n%s", newAppends[0])
	}
	if !strings.Contains(prompts[0], "REQUIRED") {
		t.Fatalf("turn 1 session/prompt missing REQUIRED toolChoiceNote:\n%s", prompts[0])
	}
	if strings.Contains(prompts[1], "REQUIRED") {
		t.Fatalf("turn 2 auto session/prompt unexpectedly carried REQUIRED:\n%s", prompts[1])
	}
}

func TestToolFilteringAndDigestIncludeType(t *testing.T) {
	tools := []toolDef{
		{Type: "web_search_20250305", Name: "web_search"},
		{Type: "tool_search_tool_bm25_20251119", Name: "tool_search"},
		{Type: "custom_20260101", Name: "CustomTool", Description: "Client tool with versioned type", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "PlainTool", Description: "Standard client tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	active, allowed, _, err := resolveActiveTools(tools, nil)
	if err != nil {
		t.Fatalf("resolveActiveTools: %v", err)
	}
	if len(active) != 2 || !allowed["CustomTool"] || !allowed["PlainTool"] || allowed["web_search"] || allowed["tool_search"] {
		t.Fatalf("active=%+v allowed=%v", active, allowed)
	}

	d1 := toolDefDigest(toolDef{Type: "v1", Name: "T", InputSchema: json.RawMessage(`{"type":"object"}`)})
	d2 := toolDefDigest(toolDef{Type: "v2", Name: "T", InputSchema: json.RawMessage(`{"type":"object"}`)})
	if d1 == d2 {
		t.Fatal("toolDefDigest must include toolDef.Type")
	}
}

func TestDisableParallelToolUseAndParserHardening(t *testing.T) {
	tag := newToolTag()
	allowed := map[string]bool{"Read": true, "Write": true}

	t.Run("disable_parallel_tool_use emits at most one tool_use without XML leak", func(t *testing.T) {
		raw := fmt.Sprintf(`<%s>{"name":"Read","input":{"path":"a.go"}}</%s><%s>{"name":"Write","input":{"path":"b.go"}}</%s>`, tag, tag, tag, tag)
		msg, unrecordable := buildAnthropicMessageWithToolsOpts("msg_1", "model-alpha", Result{Response: raw}, tag, allowed, nil, false, true, false)
		if !unrecordable {
			t.Fatal("expected dropped extra tool call to mark turn unrecordable")
		}
		blocks := msg["content"].([]map[string]any)
		var toolUses int
		for _, b := range blocks {
			if b["type"] == "tool_use" {
				toolUses++
			}
			if txt, ok := b["text"].(string); ok && strings.Contains(txt, tag) {
				t.Fatalf("raw XML tag leaked into prose: %q", txt)
			}
		}
		if toolUses != 1 {
			t.Fatalf("batch tool_use count = %d, want 1", toolUses)
		}

		// Streaming path enforces the same cap.
		rec := httptest.NewRecorder()
		st := newStreamTurn(rec, "msg_2", "model-alpha", tag, allowed, nil, false)
		st.disableParallel = true
		for i := 0; i < len(raw); i++ {
			st.delta(raw[i : i+1])
		}
		st.finishBlocks(Result{Response: raw})
		if !st.droppedExtraTool {
			t.Fatal("expected streaming turn to mark droppedExtraTool")
		}
		if got := strings.Count(rec.Body.String(), `"type":"tool_use"`); got != 1 {
			t.Fatalf("stream tool_use count = %d, want 1:\n%s", got, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), tag) {
			t.Fatalf("raw XML tag leaked into SSE stream:\n%s", rec.Body.String())
		}
	})

	t.Run("markdown closing code fence before tool tag is preserved in batch and 1-byte stream", func(t *testing.T) {
		raw := "```go\nfmt.Println(\"hi\")\n```\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">"
		batch, _ := buildAnthropicMessageWithToolsOpts("msg_b", "model-alpha", Result{Response: raw}, tag, allowed, nil, false, false, false)
		blocks := batch["content"].([]map[string]any)
		if len(blocks) != 2 || blocks[0]["type"] != "text" || blocks[1]["type"] != "tool_use" {
			t.Fatalf("batch blocks = %+v, want [text, tool_use]", blocks)
		}
		wantText := "```go\nfmt.Println(\"hi\")\n```\n"
		if blocks[0]["text"] != wantText {
			t.Fatalf("batch text = %q, want %q", blocks[0]["text"], wantText)
		}

		rec := httptest.NewRecorder()
		st := newStreamTurn(rec, "msg_s", "model-alpha", tag, allowed, nil, false)
		for i := 0; i < len(raw); i++ {
			st.delta(raw[i : i+1])
		}
		st.finishBlocks(Result{Response: raw})
		if len(st.emitted) != 2 {
			t.Fatalf("stream emitted = %+v, want 2 blocks", st.emitted)
		}
		if st.emitted[0].(map[string]any)["text"] != wantText {
			t.Fatalf("stream text = %q, want %q", st.emitted[0].(map[string]any)["text"], wantText)
		}
	})

	t.Run("closing tool tag inside JSON string literal does not truncate payload", func(t *testing.T) {
		payload := fmt.Sprintf(`{"name":"Write","input":{"content":"example </%s> inside string"}}`, tag)
		raw := fmt.Sprintf("<%s>%s</%s>", tag, payload, tag)
		for _, stream := range []bool{false, true} {
			var calls []toolCall
			p := newResponseParser(tag, allowed, nil)
			emit := func(ev parsedEvent) {
				if ev.kind == parsedEventTool {
					calls = append(calls, ev.call)
				}
			}
			if stream {
				for i := 0; i < len(raw); i++ {
					p.feed(raw[i:i+1], emit)
				}
			} else {
				p.feed(raw, emit)
			}
			p.finish(emit, false)
			if len(calls) != 1 || calls[0].Name != "Write" {
				t.Fatalf("stream=%v calls=%+v, want 1 Write call", stream, calls)
			}
			var in map[string]string
			if err := json.Unmarshal(calls[0].Input, &in); err != nil {
				t.Fatalf("stream=%v invalid input json: %v", stream, err)
			}
			want := fmt.Sprintf("example </%s> inside string", tag)
			if in["content"] != want {
				t.Fatalf("stream=%v content = %q, want %q", stream, in["content"], want)
			}
		}
	})
}

func TestSessionStoreConcurrencyAndForkOnlyRetention(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	var sA, sB acpSessionStore
	sA.setPath(storePath)
	sB.setPath(storePath)

	mkSess := func(sid string, seed byte) *acpSession {
		var fp, h1, h2 [32]byte
		fp[0], h1[0], h2[0] = seed, seed+1, seed+2
		return &acpSession{
			sessionID:  sid,
			cfg:        sessionConfig{fingerprint: fp},
			msgHashes:  [][32]byte{h1, h2},
			turnMsgIDs: map[int]string{1: "m-" + sid},
			updatedAt:  time.Now().Unix(),
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		(&sessionLease{store: &sA, kind: leaseFresh}).Commit(mkSess("sid-A", 1))
	}()
	go func() {
		defer wg.Done()
		(&sessionLease{store: &sB, kind: leaseFresh}).Commit(mkSess("sid-B", 10))
	}()
	wg.Wait()

	var reader acpSessionStore
	reader.setPath(storePath)
	reader.mu.Lock()
	reader.loadLocked()
	count := len(reader.entries)
	reader.mu.Unlock()
	if count != 2 {
		t.Fatalf("concurrent store commits lost an entry: got %d entries on disk, want 2", count)
	}

	// Claiming marks inUse without deleting from disk; Abort(true) marks forkOnly.
	sessA := mkSess("sid-A", 1)
	q := sessionMatchQuery{
		cfg:       sessA.cfg,
		msgHashes: append(append([][32]byte(nil), sessA.msgHashes...), [32]byte{99}),
	}
	lease := sA.claim(q, true, true, func(string) bool { return true })
	if lease.kind != leaseContinue {
		t.Fatalf("lease.kind = %v, want leaseContinue", lease.kind)
	}
	// A second concurrent claim must NOT double-claim the in-flight session.
	lease2 := sA.claim(q, true, true, func(string) bool { return true })
	if lease2.kind == leaseContinue {
		t.Fatal("inUse session was double-claimed")
	}
	// Abort(true) keeps the entry as forkOnly because it has turnMsgIDs.
	lease.Abort(true)
	lease3 := sA.claim(q, true, true, func(string) bool { return true })
	if lease3.kind != leaseFork {
		t.Fatalf("after Abort(true) with turnMsgIDs, lease3.kind = %v, want leaseFork", lease3.kind)
	}
	// Evict removes the dead session permanently.
	lease3.Evict()
	lease4 := sA.claim(q, true, true, func(string) bool { return true })
	if lease4.kind != leaseFresh {
		t.Fatalf("after Evict(), lease4.kind = %v, want leaseFresh", lease4.kind)
	}
}

func TestThinkingGatingByRequestAndDisplay(t *testing.T) {
	agy, _ := fakeACPAgy(t)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	cases := []struct {
		name     string
		thinking string
		want     bool
	}{
		{"omitted_suppresses_thinking", "", false},
		{"disabled_suppresses_thinking", `,"thinking":{"type":"disabled"}`, false},
		{"display_omitted_suppresses_thinking", `,"thinking":{"type":"enabled","budget_tokens":4096,"display":"omitted"}`, false},
		{"enabled_emits_thinking", `,"thinking":{"type":"enabled","budget_tokens":4096}`, true},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				body := fmt.Sprintf(`{"model":"model-alpha","stream":%v%s,"messages":[{"role":"user","content":"hi"}]}`, stream, tc.thinking)
				rec := httptest.NewRecorder()
				s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				hasThinking := strings.Contains(rec.Body.String(), `"type":"thinking"`) || strings.Contains(rec.Body.String(), `"thinking_delta"`)
				if hasThinking != tc.want {
					t.Fatalf("hasThinking = %v, want %v:\n%s", hasThinking, tc.want, rec.Body.String())
				}
			})
		}
	}
}

func TestACPEffortAdvertisementAndGracefulFallback(t *testing.T) {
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-%s","configOptions":[{"id":"thought_level","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}]}}\n' "$id" "$sess_n"
      ;;
    *'"method":"session/set_model"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"thought_level","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}]}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      case "$line" in
        *'"value":"none"'*|*'"value":"xhigh"'*)
          printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"unsupported effort"}}\n' "$id"
          ;;
        *)
          printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
          ;;
      esac
      ;;
    *'"method":"session/prompt"'*)
      sid=$(printf '%s\n' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	// 1. thinking:disabled -> effort="none", not advertised -> skipped cleanly, succeeds 200.
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"no thinking"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("disabled thinking status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// 2. effort="xhigh" -> clamped to advertised "high", succeeds 200.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","output_config":{"effort":"xhigh"},"messages":[{"role":"user","content":"max effort"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("xhigh clamped status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), `"value":"high"`) {
		t.Fatalf("expected xhigh clamped to high in session/set_config_option:\n%s", logRaw)
	}
	if strings.Contains(string(logRaw), `"value":"none"`) {
		t.Fatalf("expected unadvertised effort=none to be skipped:\n%s", logRaw)
	}
}

func TestP22StopReasonsPrefillAndJSONFence(t *testing.T) {
	t.Run("stop reason mappings", func(t *testing.T) {
		if got := mapUpstreamStopReason("model_context_window_exceeded"); got != "model_context_window_exceeded" {
			t.Fatalf("got %q", got)
		}
		if got := mapUpstreamStopReason("max_turn_requests"); got != "pause_turn" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("max_tokens drops unclosed tool tag and preserves stop_reason", func(t *testing.T) {
		tag := newToolTag()
		allowed := map[string]bool{"Read": true}
		raw := fmt.Sprintf(`prefix <%s>{"name":"Read","input":{"path":"cut`, tag)

		msg, _ := buildAnthropicMessageWithToolsOpts("msg_1", "model-alpha", Result{Response: raw, StopReason: "max_tokens"}, tag, allowed, nil, false, false, false)
		if msg["stop_reason"] != "max_tokens" {
			t.Fatalf("stop_reason = %v, want max_tokens", msg["stop_reason"])
		}
		blocks := msg["content"].([]map[string]any)
		if len(blocks) != 1 || blocks[0]["text"] != "prefix " {
			t.Fatalf("batch blocks = %+v, want partial tag dropped", blocks)
		}

		rec := httptest.NewRecorder()
		st := newStreamTurn(rec, "msg_2", "model-alpha", tag, allowed, nil, false)
		st.delta(raw)
		sr, _ := st.finishBlocks(Result{Response: raw, StopReason: "max_tokens"})
		if sr != "max_tokens" {
			t.Fatalf("stream stop_reason = %q, want max_tokens", sr)
		}
		if strings.Contains(rec.Body.String(), tag) {
			t.Fatalf("partial tool tag leaked on max_tokens:\n%s", rec.Body.String())
		}
	})

	t.Run("trailing assistant prefill wrapped in fresh and delta turns", func(t *testing.T) {
		msgs := []message{
			{Role: "user", Content: "return json"},
			{Role: "assistant", Content: `{"ok":`},
		}
		bare, _, _, _ := flattenMessages(msgs, nil)
		if !strings.Contains(bare, "<assistant_prefill>") || !strings.Contains(bare, `{"ok":`) {
			t.Fatalf("fresh prompt missing assistant_prefill wrapper: %q", bare)
		}
		delta, _ := buildDeltaPrompt(msgs, 0, "", nil, "")
		if !strings.Contains(delta, "<assistant_prefill>") || !strings.Contains(delta, `{"ok":`) {
			t.Fatalf("delta prompt missing assistant_prefill wrapper: %q", delta)
		}
	})

	t.Run("json_schema strips outer markdown code fences in batch and stream", func(t *testing.T) {
		fenced := "```json\n{\"ok\":true}\n```"
		msg, _ := buildAnthropicMessageWithToolsOpts("msg_j1", "model-alpha", Result{Response: fenced}, "", nil, nil, false, false, true)
		blocks := msg["content"].([]map[string]any)
		if len(blocks) != 1 || blocks[0]["text"] != `{"ok":true}` {
			t.Fatalf("batch unfenced text = %+v, want raw JSON", blocks)
		}

		rec := httptest.NewRecorder()
		st := newStreamTurn(rec, "msg_j2", "model-alpha", "", nil, nil, false)
		st.stripJSONFence = true
		for i := 0; i < len(fenced); i++ {
			st.delta(fenced[i : i+1])
		}
		st.finishBlocks(Result{Response: fenced})
		if len(st.emitted) != 1 || st.emitted[0].(map[string]any)["text"] != `{"ok":true}` {
			t.Fatalf("stream unfenced emitted = %+v, want raw JSON", st.emitted)
		}
	})
}

func TestAnthropicWireParityAndMultiChunkWarning(t *testing.T) {
	modelsScript := `if [ "$1" = "models" ]; then
  printf 'model-alpha-high\tModel Alpha (High)\nmodel-alpha-low\tModel Alpha (Low)\n'
  exit 0
fi
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-w"}}\n' "$id" ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-w","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"\n"}}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-w","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ "}}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-w","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Individual "}}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-w","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"quota reached."}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, modelsScript), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	// 1. GET /v1/models/{id} returns single model + request-id.
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models/model-alpha", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("request-id"), "req_") {
		t.Fatalf("/v1/models/model-alpha status=%d reqid=%q body=%s", rec.Code, rec.Header().Get("request-id"), rec.Body.String())
	}
	var m Model
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || m.ID != "model-alpha" {
		t.Fatalf("decoded model = %+v err=%v", m, err)
	}

	// 2. Unknown model -> JSON 404 not_found_error.
	rec404 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/v1/models/no-such-model", nil))
	if rec404.Code != http.StatusNotFound || !strings.Contains(rec404.Body.String(), `"type":"not_found_error"`) {
		t.Fatalf("unknown model status=%d body=%s", rec404.Code, rec404.Body.String())
	}

	// 3. Unknown route -> JSON 404 not_found_error + request-id.
	recRoute := httptest.NewRecorder()
	s.Handler().ServeHTTP(recRoute, httptest.NewRequest(http.MethodGet, "/v1/unknown-route", nil))
	if recRoute.Code != http.StatusNotFound || !strings.HasPrefix(recRoute.Header().Get("request-id"), "req_") || !strings.Contains(recRoute.Body.String(), `"type":"not_found_error"`) {
		t.Fatalf("unknown route status=%d reqid=%q body=%s", recRoute.Code, recRoute.Header().Get("request-id"), recRoute.Body.String())
	}

	// 4. Multi-chunk split quota banner -> 429 + Retry-After header.
	recWarn := httptest.NewRecorder()
	s.Handler().ServeHTTP(recWarn, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","stream":true,"messages":[{"role":"user","content":"hi"}]}`)))
	if recWarn.Code != http.StatusTooManyRequests || recWarn.Header().Get("Retry-After") == "" {
		t.Fatalf("multi-chunk quota banner status=%d retry-after=%q body=%s", recWarn.Code, recWarn.Header().Get("Retry-After"), recWarn.Body.String())
	}

	// 5. classifyAgyError codes: PERMISSION_DENIED, NOT_FOUND, quota beats -32602.
	if st, kind := classifyAgyError(errors.New(`AGY_ERROR:{"short_error":"PERMISSION_DENIED"}`)); st != http.StatusForbidden || kind != "permission_error" {
		t.Fatalf("PERMISSION_DENIED -> %d %q", st, kind)
	}
	if st, kind := classifyAgyError(errors.New(`AGY_ERROR:{"short_error":"NOT_FOUND"}`)); st != http.StatusNotFound || kind != "not_found_error" {
		t.Fatalf("NOT_FOUND -> %d %q", st, kind)
	}
	if st, kind := classifyAgyError(&acpRPCError{Code: -32602, Message: "quota exhausted"}); st != http.StatusTooManyRequests || kind != "rate_limit_error" {
		t.Fatalf("quota on -32602 -> %d %q", st, kind)
	}
}

func TestACPUsageUpdateContextWindowPopulatesModels(t *testing.T) {
	script := `if [ "$1" = "models" ]; then
  printf 'model-alpha-high\tModel Alpha (High)\n'
  exit 0
fi
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-cw"}}\n' "$id" ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-cw","update":{"sessionUpdate":"usage_update","used":1200,"size":1000000}}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-cw","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":1000,"outputTokens":200}}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha-high","messages":[{"role":"user","content":"hi"}]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("turn status=%d body=%s", rec.Code, rec.Body.String())
	}

	recM := httptest.NewRecorder()
	s.Handler().ServeHTTP(recM, httptest.NewRequest(http.MethodGet, "/v1/models/model-alpha", nil))
	if recM.Code != http.StatusOK {
		t.Fatalf("modelByID status=%d body=%s", recM.Code, recM.Body.String())
	}
	var m Model
	if err := json.Unmarshal(recM.Body.Bytes(), &m); err != nil || m.ContextWindow != 1000000 {
		t.Fatalf("bare model context_window = %d (err=%v), want 1000000", m.ContextWindow, err)
	}
}

func TestSeededToolNamesAndOversizedDeltaClosesSuperseded(t *testing.T) {
	msgs := []message{
		{Role: "user", Content: "check file"},
		{Role: "assistant", Content: []any{
			map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Read", "input": map[string]any{"path": "a.go"}},
		}},
		{Role: "user", Content: []any{
			map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "contents"},
		}},
		{Role: "assistant", Content: "done"},
		{Role: "user", Content: "next"},
	}
	full, _ := buildSeededSystem("SYS", msgs, 4, false, false, "")
	if !strings.Contains(full, "[tool result Read tool_use_id=toolu_1]") {
		t.Fatalf("seeded transcript missed tool name attribution:\n%s", full)
	}

	origCap := acpMaxPromptBytes
	acpMaxPromptBytes = 256
	t.Cleanup(func() { acpMaxPromptBytes = origCap })

	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","messages":[{"role":"user","content":"small turn"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Turn 2 sends an oversized delta (> 256 bytes), forcing a seeded fresh session
	// and closing the superseded loaded session.
	bigDelta := strings.Repeat("oversized ", 40)
	b2 := fmt.Sprintf(`{"model":"model-alpha","messages":[{"role":"user","content":"small turn"},{"role":"assistant","content":"reply-1"},{"role":"user","content":%q}]}`, bigDelta)
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(b2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), `"method":"session/close"`) {
		t.Fatalf("expected session/close for superseded loaded session:\n%s", logRaw)
	}
}

func TestUpdateResilienceCapabilitiesAndTruncation(t *testing.T) {
	// Fake agy omits sessionCapabilities and returns <truncated 4096 bytes> on turn 2.
	script := `turn_n=0
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-r"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      turn_n=$((turn_n + 1))
      if [ "$turn_n" = "1" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-r","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}\n'
      else
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-r","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"partial <truncated 4096 bytes> end"}}}}\n'
      fi
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4}}}\n' "$id"
      ;;
  esac
done`
	var pathBuf bytes.Buffer
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir(), PathLog: &pathBuf}
	t.Cleanup(s.Close)

	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","messages":[{"role":"user","content":"one"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Non-streaming turn 2 sees <truncated 4096 bytes> -> returns error + logs warning.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","messages":[{"role":"user","content":"two"}]}`)))
	if rec2.Code == http.StatusOK {
		t.Fatalf("expected non-streaming truncation marker to error, got 200: %s", rec2.Body.String())
	}

	logs := pathBuf.String()
	if got := strings.Count(logs, "missing expected capabilities"); got != 1 {
		t.Fatalf("missing capabilities warning count = %d, want 1:\n%s", got, logs)
	}
	if !strings.Contains(logs, "silent truncation marker <truncated 4096 bytes>") {
		t.Fatalf("expected silent truncation warning in PathLog:\n%s", logs)
	}
}

func TestSyncAuthSymlinkValidationAndRevalidation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.json")
	dst := filepath.Join(dir, "dst.json")

	if err := os.WriteFile(src, []byte(`{"token":"good"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(src, past, past); err != nil {
		t.Fatal(err)
	}

	// 1. Newer corrupt JSON regular file at dst must NOT overwrite valid src.
	if err := os.WriteFile(dst, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := syncAuthSymlink(src, dst)
	if err != nil || !changed {
		t.Fatalf("corrupt dst repair: changed=%v err=%v", changed, err)
	}
	gotSrc, _ := os.ReadFile(src)
	if string(gotSrc) != `{"token":"good"}` {
		t.Fatalf("corrupt dst clobbered src: %q", gotSrc)
	}
	// Repeat sync is a no-op.
	changed, err = syncAuthSymlink(src, dst)
	if err != nil || changed {
		t.Fatalf("repeat sync: changed=%v err=%v", changed, err)
	}

	// 2. Newer valid JSON regular file at dst copies back to src and restores symlink.
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte(`{"token":"refreshed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = syncAuthSymlink(src, dst)
	if err != nil || !changed {
		t.Fatalf("valid dst copyback: changed=%v err=%v", changed, err)
	}
	gotSrc, _ = os.ReadFile(src)
	if string(gotSrc) != `{"token":"refreshed"}` {
		t.Fatalf("valid dst did not copy back to src: %q", gotSrc)
	}
	if target, err := os.Readlink(dst); err != nil || target != src {
		t.Fatalf("dst symlink not restored: target=%q err=%v", target, err)
	}
}

func TestExtractSystemTextNativeAgyMode(t *testing.T) {
	billing := map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.337; cc_entrypoint=cli;"}
	sdkID := map[string]any{"type": "text", "text": "You are a Claude agent, built on Anthropic's Claude Agent SDK."}
	cliID := map[string]any{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK."}
	harness := map[string]any{"type": "text", "text": "\nYou are an interactive agent that helps users.\n\n# Harness\n - Text output\n"}
	custom := map[string]any{"type": "text", "text": "You are a strict SQL reviewer."}

	if got := extractSystemText([]any{billing, sdkID, harness}, false); got != "" {
		t.Fatalf("default SDK system prompt must yield empty baseSys in native mode, got %q", got)
	}
	if got := extractSystemText([]any{billing, cliID, harness}, false); got != "" {
		t.Fatalf("default CLI system prompt must yield empty baseSys in native mode, got %q", got)
	}
	if got := extractSystemText([]any{billing, sdkID, custom}, false); got != "You are a strict SQL reviewer." {
		t.Fatalf("custom --system-prompt must be preserved in native mode, got %q", got)
	}
	if got := extractSystemText([]any{custom}, false); got != "You are a strict SQL reviewer." {
		t.Fatalf("non-Claude-Code API block array must be preserved verbatim, got %q", got)
	}
	if got := extractSystemText([]any{cliID, harness}, false); !strings.Contains(got, "# Harness") {
		t.Fatalf("block array without billing header must be preserved verbatim, got %q", got)
	}
	customMention := map[string]any{"type": "text", "text": "Review PRs for the Claude Agent SDK docs."}
	if got := extractSystemText([]any{billing, sdkID, customMention}, false); got != "Review PRs for the Claude Agent SDK docs." {
		t.Fatalf("custom prompt mentioning SDK must not be falsely dropped, got %q", got)
	}
	if got := extractSystemText("Summarize this conversation.", false); got != "Summarize this conversation." {
		t.Fatalf("plain string system prompt must be preserved verbatim, got %q", got)
	}
	if got := extractSystemText([]any{billing, sdkID, harness}, true); !strings.Contains(got, "# Harness") || strings.Contains(got, "x-anthropic-billing-header:") {
		t.Fatalf("appendClientSystem=true must keep client harness while stripping billing header, got %q", got)
	}

	// End-to-end ACP check: a default Claude Code request with tools sends only the
	// tool bridge in systemPrompt.append and omits Claude Code's built-in identity/harness.
	agy, logPath, _ := fullCapACPAgy(t, "")
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	body, _ := json.Marshal(map[string]any{
		"model":    "model-alpha",
		"system":   []any{billing, sdkID, harness},
		"tools":    []any{map[string]any{"name": "Read", "description": "Read a file", "input_schema": map[string]any{"type": "object"}}},
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("native agy system mode turn status=%d body=%s", rec.Code, rec.Body.String())
	}
	logRaw, _ := os.ReadFile(logPath)
	var appended string
	for _, line := range strings.Split(string(logRaw), "\n") {
		if strings.Contains(line, `"method":"session/new"`) {
			appended = acpLineAppend(t, line)
		}
	}
	if strings.Contains(appended, "Claude Agent SDK") || strings.Contains(appended, "# Harness") {
		t.Fatalf("systemPrompt.append must not include Claude Code built-in prompt in native mode:\n%s", appended)
	}
	if !strings.Contains(appended, "Read") {
		t.Fatalf("systemPrompt.append must still carry tool bridge instructions:\n%s", appended)
	}
}
