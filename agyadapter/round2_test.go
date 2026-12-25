package agyadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestThinkingDisplaySummarizedStaysVisible(t *testing.T) {
	agy, _ := fakeACPAgy(t)
	s := &Server{Agy: agy, WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			body := fmt.Sprintf(`{"model":"model-alpha","stream":%v,"thinking":{"type":"adaptive","display":"summarized"},"messages":[{"role":"user","content":"hi"}]}`, stream)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			hasThinking := strings.Contains(rec.Body.String(), `"type":"thinking"`) || strings.Contains(rec.Body.String(), `"thinking_delta"`)
			if !hasThinking {
				t.Fatalf("display=summarized must emit thinking blocks:\n%s", rec.Body.String())
			}
		})
	}
}

func TestExtractSystemTextTightHarnessMatchAndAppendSanitization(t *testing.T) {
	billing := map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.337; cc_entrypoint=cli;"}
	sdkID := map[string]any{"type": "text", "text": "You are a Claude agent, built on Anthropic's Claude Agent SDK."}
	shortCustom := map[string]any{"type": "text", "text": "You are an interactive agent that reviews SQL migrations."}
	longHarness := map[string]any{
		"type": "text",
		"text": "You are an interactive agent that helps users with software engineering tasks.\n" +
			strings.Repeat("Guideline details for tool usage and workflow hygiene.\n", 12) +
			"# Environment\nWorking directory info.\n",
	}
	secHarness := map[string]any{
		"type": "text",
		"text": "IMPORTANT: Assist with authorized security testing only.\n\n# Harness\n - Text output\n",
	}

	if got := extractSystemText([]any{billing, sdkID, shortCustom}, false); got != "You are an interactive agent that reviews SQL migrations." {
		t.Fatalf("short custom --system-prompt was dropped or altered: %q", got)
	}
	if got := extractSystemText([]any{billing, sdkID, longHarness}, false); got != "" {
		t.Fatalf("long multi-signal harness block should be omitted in native mode, got %q", got)
	}
	gotAppend := extractSystemText([]any{billing, sdkID, secHarness}, true)
	if !strings.Contains(gotAppend, "# Harness") {
		t.Fatalf("append mode must keep harness body: %q", gotAppend)
	}
	if strings.Contains(gotAppend, "Claude Agent SDK") || strings.Contains(gotAppend, "Assist with authorized security testing") {
		t.Fatalf("append mode leaked unsanitized boilerplate: %q", gotAppend)
	}
}

func TestResolveEffortDisabledPrecedenceAndContinuedStepDown(t *testing.T) {
	got := resolveEffortWithFixed(messagesRequest{
		Thinking:     &thinkingConfig{Type: "disabled"},
		OutputConfig: &outputConfig{Effort: "high"},
	}, false)
	if got != "none" {
		t.Fatalf("resolveEffortWithFixed(thinking=disabled, output_config.effort=high) = %q, want none", got)
	}

	picked, ok := pickAdvertisedEffort("none", []string{"low", "medium", "high"})
	if !ok || picked != "low" {
		t.Fatalf("pickAdvertisedEffort(none, [low medium high]) = (%q, %v), want (low, true)", picked, ok)
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	t.Setenv("AGY_TEST_STEP_LOG", logPath)
	script := `while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_STEP_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{},"resume":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-step","configOptions":[{"id":"thought_level","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}]}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"configOptions":[{"id":"thought_level","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}]}}\n' "$id"
      ;;
    *'"method":"session/set_config_option"'*)
      case "$line" in
        *'"value":"none"'*) printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"unsupported"}}\n' "$id" ;;
        *) printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id" ;;
      esac
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-step","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":2}}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	// Turn 1 sets high effort.
	rec1 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","output_config":{"effort":"high"},"messages":[{"role":"user","content":"turn 1"}]}`)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Turn 2 continues the same session with thinking disabled + stale output_config.effort=high.
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"model-alpha","thinking":{"type":"disabled"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"turn 1"},{"role":"assistant","content":[{"type":"text","text":"answer"}]},{"role":"user","content":"turn 2"}]}`)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	logRaw, _ := os.ReadFile(logPath)
	logStr := string(logRaw)
	if strings.Count(logStr, `"method":"session/new"`) != 1 {
		t.Fatalf("expected turn 2 to continue the existing session:\n%s", logStr)
	}
	if !strings.Contains(logStr, `"value":"high"`) || !strings.Contains(logStr, `"value":"low"`) {
		t.Fatalf("expected high on turn 1 and step-down to low on turn 2:\n%s", logStr)
	}
}

func TestMaxTokensUnclosedTagTruncationMarksTurnUnrecordable(t *testing.T) {
	const tag = "ccmorph_tool_call_trunc"
	allowed := map[string]bool{"Read": true}
	raw := "Working on it.\n<" + tag + `>{"name":"Read","input":{"path":"a.go"`
	msg, unrecordable := buildAnthropicMessageWithToolsOpts("msg_1", "model-alpha", Result{
		Response:   raw,
		StopReason: "max_tokens",
	}, tag, allowed, nil, false, false, false)
	if !unrecordable {
		t.Fatalf("expected max_tokens unclosed-tag truncation to be unrecordable; msg=%+v", msg)
	}
	encoded, _ := json.Marshal(msg)
	if strings.Contains(string(encoded), tag) {
		t.Fatalf("unclosed tag leaked into batch message: %s", encoded)
	}

	// Streaming end-to-end: truncated unclosed tool tag must not commit the session.
	dir := t.TempDir()
	logPath := filepath.Join(dir, "trunc.jsonl")
	t.Setenv("AGY_TEST_TRUNC_LOG", logPath)
	script := `while IFS= read -r line; do
  printf '%s\n' "$line" >> "$AGY_TEST_TRUNC_LOG"
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sid-trunc"}}\n' "$id"
      ;;
    *'"method":"session/set_model"'*|*'"method":"session/set_config_option"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      tag=$(printf '%s\n' "$line" | sed -n 's/.*\(ccmorph_tool_call_[0-9a-f][0-9a-f]*\).*/\1/p')
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sid-trunc","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Prefix.<%s>{\\"name\\":\\"Read\\",\\"input\\":{"}}}}\n' "$tag"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"max_tokens","usage":{"inputTokens":10,"outputTokens":20}}}\n' "$id"
      ;;
    *'"method":"session/close"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done`
	s := &Server{Agy: fakeAgy(t, script), WorkDir: t.TempDir()}
	t.Cleanup(s.Close)

	reqBody := `{"model":"model-alpha","stream":true,"tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"read"}]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	s.pool.store.mu.Lock()
	stored := len(s.pool.store.entries)
	s.pool.store.mu.Unlock()
	if stored != 0 {
		t.Fatalf("truncated unclosed-tag session was committed to store (%d entries), want 0", stored)
	}
	logRaw, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logRaw), `"method":"session/close"`) {
		t.Fatalf("truncated unclosed-tag session was not closed:\n%s", logRaw)
	}
}

func TestNormalizeACPUsageInputOnlyUsedTokens(t *testing.T) {
	cases := []struct {
		name   string
		u      acpUsage
		used   int
		wantIn int
	}{
		{
			name:   "input_only_used_equals_rawIn_plus_cached",
			u:      acpUsage{InputTokens: 2000, OutputTokens: 50, CachedReadTokens: 1000},
			used:   3000,
			wantIn: 2000,
		},
		{
			name:   "input_only_used_equals_rawIn_inclusive_of_cached",
			u:      acpUsage{InputTokens: 2000, OutputTokens: 50, CachedReadTokens: 1000},
			used:   2000,
			wantIn: 1000,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inTok, _, _, _, _ := normalizeACPUsage(tc.u, tc.used)
			if inTok != tc.wantIn {
				t.Fatalf("inputTokens = %d, want %d", inTok, tc.wantIn)
			}
		})
	}
}

func TestSessionStoreInUseSkippedByPreferredToolTagAndClaimFork(t *testing.T) {
	var st acpSessionStore
	fp := [32]byte{7}
	h1 := [32]byte{1}
	h2 := [32]byte{2}
	h3 := [32]byte{3}
	h4 := [32]byte{4}
	h5 := [32]byte{5}
	tools := []toolDef{{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	digests := buildToolDigests(tools)

	busy := &acpSession{
		sessionID:  "sid-busy",
		cfg:        sessionConfig{fingerprint: fp, hasTools: true, toolTag: "tag_busy", toolDigests: digests},
		msgHashes:  [][32]byte{h1, h2, h3},
		turnMsgIDs: map[int]string{1: "m-busy"},
		updatedAt:  200,
	}
	idle := &acpSession{
		sessionID:  "sid-idle",
		cfg:        sessionConfig{fingerprint: fp, hasTools: true, toolTag: "tag_idle", toolDigests: digests},
		msgHashes:  [][32]byte{h1, h5},
		turnMsgIDs: map[int]string{0: "m-idle"},
		updatedAt:  100,
	}
	st.upsert(idle)
	st.upsert(busy)

	// Lease sid-busy so it is inUse.
	lease := st.claim(sessionMatchQuery{
		cfg:       sessionConfig{fingerprint: fp, hasTools: true, toolTag: "tag_busy", toolDigests: digests},
		tools:     tools,
		msgHashes: [][32]byte{h1, h2, h3, h4},
	}, true, true, func(string) bool { return true })
	if lease.kind != leaseContinue || lease.session.sessionID != "sid-busy" {
		t.Fatalf("expected continue lease on sid-busy, got %+v", lease)
	}

	// preferredToolTag must skip inUse sid-busy (prefix 2) and pick idle sid-idle's tag (prefix 1).
	if tag := st.preferredToolTag(sessionMatchQuery{
		cfg:       sessionConfig{fingerprint: fp, hasTools: true, toolDigests: digests},
		tools:     tools,
		msgHashes: [][32]byte{h1, h2, h4},
	}); tag != "tag_idle" {
		t.Fatalf("preferredToolTag = %q, want tag_idle (must skip inUse sid-busy)", tag)
	}

	// claimFork must skip inUse sid-busy (prefix 2) and fork idle sid-idle (prefix 1) instead.
	forkLease := st.claimFork(sessionMatchQuery{
		cfg:       sessionConfig{fingerprint: fp, hasTools: true, toolTag: "tag_idle", toolDigests: digests},
		tools:     tools,
		msgHashes: [][32]byte{h1, h2, h4},
	}, func(string) bool { return true })
	if forkLease.kind != leaseFork || forkLease.session.sessionID != "sid-idle" {
		t.Fatalf("claimFork = (%v, %+v), want fork on sid-idle", forkLease.kind, forkLease.session)
	}
	lease.Abort(false)
}

func TestModelWindowsPersistAcrossServerRestart(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, ".agy-acp-sessions.json")
	modelsScript := `if [ "$1" = "models" ]; then
  printf 'model-alpha-high\tModel Alpha (High)\n'
  exit 0
fi`
	agy := fakeAgy(t, modelsScript)

	s1 := &Server{Agy: agy, SessionStorePath: storePath}
	s1.recordContextWindow("model-alpha-high", 1000000)

	cachePath := filepath.Join(dir, ".agy-model-windows.json")
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected persisted model windows file at %s: %v", cachePath, err)
	}

	// Cold server restart: /v1/models must immediately report context_window=1000000.
	s2 := &Server{Agy: agy, SessionStorePath: storePath}
	rec := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data []Model `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Data) == 0 {
		t.Fatalf("expected models in /v1/models response: %s", rec.Body.String())
	}
	for _, m := range payload.Data {
		if m.ContextWindow != 1000000 {
			t.Fatalf("model %q context_window = %d, want 1000000 after restart", m.ID, m.ContextWindow)
		}
	}
}

func TestLoadModelsSyncsRefreshedStrictAuthSymlinks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	userGemini := filepath.Join(home, ".gemini")
	strictDir := filepath.Join(userGemini, acpIsolatedGeminiDirName, "antigravity-cli")
	if err := os.MkdirAll(strictDir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(userGemini, "oauth_creds.json")
	dst := filepath.Join(userGemini, acpIsolatedGeminiDirName, "oauth_creds.json")

	oldTime := time.Now().Add(-2 * time.Minute)
	newTime := time.Now().Add(-10 * time.Second)
	if err := os.WriteFile(src, []byte(`{"token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(src, oldTime, oldTime)
	if err := os.WriteFile(dst, []byte(`{"token":"refreshed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dst, newTime, newTime)

	modelsScript := `if [ "$1" = "models" ]; then
  printf 'model-alpha\tModel Alpha\n'
  exit 0
fi`
	s := &Server{Agy: fakeAgy(t, modelsScript)}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	gotSrc, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotSrc) != `{"token":"refreshed"}` {
		t.Fatalf("loadModels did not sync refreshed auth back to ~/.gemini: %q", gotSrc)
	}
	if target, err := os.Readlink(dst); err != nil || target != src {
		t.Fatalf("dst symlink not restored after loadModels: target=%q err=%v", target, err)
	}
}

func TestClassifyAgyErrorHardening(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantKind   string
	}{
		{"exec_not_found_is_502", fmt.Errorf("start agy: %w", exec.ErrNotFound), http.StatusBadGateway, "api_error"},
		{"worker_gone_with_not_found_is_502", fmt.Errorf("%w: sh: agy: not found", errACPWorkerGone), http.StatusBadGateway, "api_error"},
		{"deadline_exceeded_is_504", fmt.Errorf("turn timed out: %w", context.DeadlineExceeded), http.StatusGatewayTimeout, "api_error"},
		{"quota_exceeded_is_429", errors.New("upstream quota exceeded for project"), http.StatusTooManyRequests, "rate_limit_error"},
		{"http_429_is_429", errors.New("upstream returned HTTP 429"), http.StatusTooManyRequests, "rate_limit_error"},
		{"status_429_is_429", errors.New("request failed with status: 429"), http.StatusTooManyRequests, "rate_limit_error"},
		{"bare_line_number_429_not_rate_limit", errors.New("syntax failure at line 429"), http.StatusBadGateway, "api_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, kind := classifyAgyError(tc.err)
			if st != tc.wantStatus || kind != tc.wantKind {
				t.Fatalf("classifyAgyError(%v) = (%d, %q), want (%d, %q)", tc.err, st, kind, tc.wantStatus, tc.wantKind)
			}
		})
	}
}

func TestSessionStoreReloadsExternalUpdatesAndPrunesTombstones(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".agy-acp-sessions.json")
	fp := [32]byte{9}
	h1 := [32]byte{1}
	h2 := [32]byte{2}

	var stA, stB acpSessionStore
	stA.setPath(path)
	stB.setPath(path)

	stA.upsert(&acpSession{sessionID: "sid-1", cfg: sessionConfig{fingerprint: fp}, msgHashes: [][32]byte{h1}, updatedAt: 100})

	// External writer (Store B) updates sid-1 and adds sid-2 with a later mtime.
	stB.upsert(&acpSession{sessionID: "sid-1", cfg: sessionConfig{fingerprint: fp}, msgHashes: [][32]byte{h1, h2}, updatedAt: 200})
	stB.upsert(&acpSession{sessionID: "sid-2", cfg: sessionConfig{fingerprint: fp}, msgHashes: [][32]byte{h1}, updatedAt: 210})
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)

	// Store A must pick up both sid-2 and the updated sid-1 on its next read.
	got1 := stA.bestEntry(func(e *acpSession) (int, bool) {
		if e.sessionID == "sid-1" {
			return len(e.msgHashes), true
		}
		return 0, false
	})
	if got1 == nil || len(got1.msgHashes) != 2 {
		t.Fatalf("Store A did not reload updated sid-1 from disk: %+v", got1)
	}
	got2 := stA.bestEntry(func(e *acpSession) (int, bool) {
		if e.sessionID == "sid-2" {
			return 1, true
		}
		return 0, false
	})
	if got2 == nil {
		t.Fatal("Store A did not reload externally added sid-2 from disk")
	}

	// Tombstone pruning: an expired tombstone absent from disk is removed.
	stA.delete("sid-2")
	stA.mu.Lock()
	stA.deleted["sid-2"] = time.Now().Add(-48 * time.Hour).Unix()
	stA.pruneDeletedLocked(map[string]bool{"sid-1": true}, time.Now().Unix())
	_, stillPresent := stA.deleted["sid-2"]
	stA.mu.Unlock()
	if stillPresent {
		t.Fatal("expired tombstone absent from disk was not pruned")
	}
}

func TestStandaloneMaxModelNotSplitAndAcceptsEffort(t *testing.T) {
	modelsScript := `if [ "$1" = "models" ]; then
  printf 'model-standalone-max\tModel Standalone Max\nmodel-family-high\tModel Family (High)\n'
  exit 0
fi`
	s := &Server{Agy: fakeAgy(t, modelsScript)}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data []Model `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, m := range payload.Data {
		ids[m.ID] = true
	}
	if ids["model-standalone"] {
		t.Fatalf("standalone -max model must not synthesize bare base id: %+v", payload.Data)
	}
	if !ids["model-standalone-max"] || !ids["model-family"] || !ids["model-family-high"] {
		t.Fatalf("unexpected model list: %+v", payload.Data)
	}

	// Standalone -max model accepts explicit effort; labeled effort variant omits it.
	ptMax, err := s.buildMessagesPrompt(messagesRequest{
		Model:        "model-standalone-max",
		OutputConfig: &outputConfig{Effort: "high"},
		Messages:     []message{{Role: "user", Content: "hi"}},
	})
	if err != nil || ptMax.effort != "high" {
		t.Fatalf("standalone -max effort = %q err=%v, want high", ptMax.effort, err)
	}
	ptFam, err := s.buildMessagesPrompt(messagesRequest{
		Model:        "model-family-high",
		OutputConfig: &outputConfig{Effort: "low"},
		Messages:     []message{{Role: "user", Content: "hi"}},
	})
	if err != nil || ptFam.effort != "" {
		t.Fatalf("effort-variant model effort = %q err=%v, want empty", ptFam.effort, err)
	}
}

func TestServerToolOnlyToolChoiceDowngradesCleanly(t *testing.T) {
	s := &Server{}
	// 1. Only server tools declared + tool_choice=any -> downgrades cleanly (no 400).
	ptAny, err := s.buildMessagesPrompt(messagesRequest{
		Model:      "model-alpha",
		Tools:      []toolDef{{Type: "web_search_20250305", Name: "web_search"}},
		ToolChoice: &toolChoice{Type: "any"},
		Messages:   []message{{Role: "user", Content: "search"}},
	})
	if err != nil || len(ptAny.tools) != 0 {
		t.Fatalf("server-tool-only any choice: tools=%v err=%v", ptAny.tools, err)
	}

	// 2. tool_choice=tool targeting a stripped server tool alongside a client tool -> downgrades to auto.
	ptTool, err := s.buildMessagesPrompt(messagesRequest{
		Model: "model-alpha",
		Tools: []toolDef{
			{Type: "web_search_20250305", Name: "web_search"},
			{Name: "Read", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		ToolChoice: &toolChoice{Type: "tool", Name: "web_search"},
		Messages:   []message{{Role: "user", Content: "search"}},
	})
	if err != nil || !ptTool.allowed["Read"] || ptTool.toolChoiceNote != "" {
		t.Fatalf("downgraded tool choice = allowed:%v note:%q err:%v", ptTool.allowed, ptTool.toolChoiceNote, err)
	}

	// 3. No tools at all + tool_choice=any -> still errors.
	if _, err := s.buildMessagesPrompt(messagesRequest{
		Model:      "model-alpha",
		ToolChoice: &toolChoice{Type: "any"},
		Messages:   []message{{Role: "user", Content: "hi"}},
	}); err == nil {
		t.Fatal("expected error for tool_choice=any with zero declared tools")
	}
}

func TestLegitimateAnonymousCodeFenceAfterUnfencedToolPreserved(t *testing.T) {
	const tag = "ccmorph_tool_call_fence"
	allowed := map[string]bool{"Read": true}

	// Unfenced tool call followed immediately by a legitimate anonymous markdown code block.
	rawUnfenced := "<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\nplain code\n```"
	msg, _ := buildAnthropicMessageWithToolsOpts("msg_1", "model-alpha", Result{Response: rawUnfenced}, tag, allowed, nil, false, false, false)
	rawJSON, _ := json.Marshal(msg)
	if !strings.Contains(string(rawJSON), "```\\nplain code\\n```") {
		t.Fatalf("legitimate anonymous code fence after unfenced tool was stripped:\n%s", rawJSON)
	}

	// Fenced tool call still strips both its opening and closing fences.
	rawFenced := "```xml\n<" + tag + `>{"name":"Read","input":{"path":"a.go"}}</` + tag + ">\n```\nAfter"
	msgFenced, _ := buildAnthropicMessageWithToolsOpts("msg_2", "model-alpha", Result{Response: rawFenced}, tag, allowed, nil, false, false, false)
	fencedJSON, _ := json.Marshal(msgFenced)
	if strings.Contains(string(fencedJSON), "```") || !strings.Contains(string(fencedJSON), "After") {
		t.Fatalf("fenced tool wrapper was not stripped cleanly:\n%s", fencedJSON)
	}
}

func TestFlattenContentURLMediaAndEmptyTextDocument(t *testing.T) {
	blocks := []any{
		map[string]any{
			"type":   "image",
			"source": map[string]any{"type": "url", "url": "https://example.com/diagram.png"},
		},
		map[string]any{
			"type":   "document",
			"source": map[string]any{"type": "url", "url": "https://example.com/spec.pdf"},
		},
		map[string]any{
			"type":   "document",
			"source": map[string]any{"type": "text", "data": ""},
		},
		map[string]any{
			"type":   "document",
			"title":  "empty.txt",
			"source": map[string]any{"type": "text", "data": ""},
		},
	}
	got := flattenContent(blocks, nil, nil)
	for _, want := range []string{
		"[image url: https://example.com/diagram.png]",
		"[document url: https://example.com/spec.pdf]",
		"[empty text document]",
		"[document title=empty.txt]",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("flattenContent missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "text or base64 source required") || strings.Contains(got, "base64 source required") {
		t.Fatalf("unexpected fallback omission message in:\n%s", got)
	}
}

func TestUnknownTypedServerToolStrippedFailSafeWhileClientTypedToolsStayActive(t *testing.T) {
	tools := []toolDef{
		{Type: "future_server_tool_20270101", Name: "future_tool"},
		{Type: "bash_20250124", Name: "bash"},
		{Type: "text_editor_20250728", Name: "str_replace_based_edit_tool"},
		{Type: "custom_20270101", Name: "SchemaTool", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	active, allowed, eff, err := resolveActiveTools(tools, &toolChoice{Type: "tool", Name: "future_tool"})
	if err != nil {
		t.Fatalf("resolveActiveTools failed on unknown future server tool: %v", err)
	}
	if eff != nil {
		t.Fatalf("effective choice = %+v, want nil (downgraded to implicit auto)", eff)
	}
	if len(active) != 3 || allowed["future_tool"] || !allowed["bash"] || !allowed["str_replace_based_edit_tool"] || !allowed["SchemaTool"] {
		t.Fatalf("active=%+v allowed=%v", active, allowed)
	}
}

func TestACPClientPinsUsageConventionPerModelAcrossAmbiguousTurns(t *testing.T) {
	c := &acpClient{usageConv: make(map[string]usageConvention)}

	// Turn 1: unambiguous exclusive rawIn (rawIn=600, cached=2000, rawOut=100, thought=50, used=2750 => rawInExclusive + thoughtSeparate)
	in1, out1, cr1, _, th1 := c.normalizeModelUsage("model-exclusive", acpUsage{
		InputTokens:      600,
		OutputTokens:     100,
		CachedReadTokens: 2000,
		ThoughtTokens:    50,
	}, 2750)
	if in1 != 600 || out1 != 150 || cr1 != 2000 || th1 != 50 {
		t.Fatalf("turn 1 = (in=%d out=%d cr=%d th=%d), want (600,150,2000,50)", in1, out1, cr1, th1)
	}

	// Turn 2: ambiguous (usedTokens == 0, rawIn >= cached) — without pinning,
	// fallback would wrongly subtract cached (1500 - 1000 = 500). Pinned
	// rawInExclusive preserves rawIn=1500.
	in2, out2, _, _, _ := c.normalizeModelUsage("model-exclusive", acpUsage{
		InputTokens:      1500,
		OutputTokens:     80,
		CachedReadTokens: 1000,
		ThoughtTokens:    40,
	}, 0)
	if in2 != 1500 || out2 != 120 {
		t.Fatalf("turn 2 pinned exclusive = (in=%d out=%d), want (1500,120)", in2, out2)
	}

	// Different model on same worker pins independently as inclusive + thoughtIncluded.
	in3, out3, _, _, _ := c.normalizeModelUsage("model-inclusive", acpUsage{
		InputTokens:      3000,
		OutputTokens:     200,
		CachedReadTokens: 2200,
		ThoughtTokens:    50,
	}, 3200)
	if in3 != 800 || out3 != 200 {
		t.Fatalf("model-inclusive turn 1 = (in=%d out=%d), want (800,200)", in3, out3)
	}
	// Ambiguous turn (usedTokens == 0, rawOut >= thought): pinned thoughtIncluded
	// must NOT double-count thought into outputTokens.
	in4, out4, _, _, _ := c.normalizeModelUsage("model-inclusive", acpUsage{
		InputTokens:      1000,
		OutputTokens:     120,
		CachedReadTokens: 1000,
		ThoughtTokens:    60,
	}, 0)
	if in4 != 0 || out4 != 120 {
		t.Fatalf("model-inclusive turn 2 pinned = (in=%d out=%d), want (0,120)", in4, out4)
	}
}
