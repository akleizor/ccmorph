package acpbridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestACPInMemorySessionContinuationAndPermissionDenial(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logPath := filepath.Join(t.TempDir(), "rpc.log")
	t.Setenv("ACP_TEST_LOG", logPath)

	s := &Server{Backend: testBackend(), Binary: fakeCLI(t, acpFakeScript("Reply one", "", true))}
	defer s.Close()
	h := s.Handler()

	// Turn 1 opens sess-1 and denies the CLI's permission request.
	t1 := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"first question"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(t1)))
	if rec.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", rec.Code, rec.Body.String())
	}

	// Turn 2 continues exact prefix on sess-1 without opening sess-2.
	t2 := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"first question"},{"role":"assistant","content":[{"type":"text","text":"Reply one"}]},{"role":"user","content":"follow up"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(t2)))
	if rec.Code != http.StatusOK {
		t.Fatalf("turn 2 = %d: %s", rec.Code, rec.Body.String())
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	rpcLog := string(rawLog)
	if got := strings.Count(rpcLog, `"method":"session/new"`); got != 1 {
		t.Fatalf("expected 1 session/new across continued turns, got %d:\n%s", got, rpcLog)
	}
	if !strings.Contains(rpcLog, `"id":99`) || !strings.Contains(rpcLog, `"optionId":"deny"`) {
		t.Fatalf("expected permission denial reply with numeric id 99 in RPC log:\n%s", rpcLog)
	}
}

func TestACPOversizedPromptSeedsPriorHistoryAndRejectsUnseedable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldCap := acpMaxPromptBytes
	acpMaxPromptBytes = 120
	t.Cleanup(func() { acpMaxPromptBytes = oldCap })

	logPath := filepath.Join(t.TempDir(), "rpc.log")
	t.Setenv("ACP_TEST_LOG", logPath)
	s := &Server{Backend: testBackend(), Binary: fakeCLI(t, acpFakeScript("seeded ok", "", false))}
	defer s.Close()
	h := s.Handler()

	// Multi-turn history > 120 bytes, latest turn small -> prior history seeds systemPromptAppend.
	big := strings.Repeat("x", 150)
	body := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + big + `"},{"role":"assistant","content":"ok"},{"role":"user","content":"short"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("seeded turn = %d: %s", rec.Code, rec.Body.String())
	}
	rpcLog, _ := os.ReadFile(logPath)
	if !strings.Contains(string(rpcLog), "Prior conversation history") {
		t.Fatalf("expected seeded history in session/new meta:\n%s", rpcLog)
	}

	// Single oversized message cannot be seeded -> HTTP 400.
	single := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + big + `"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(single)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized single turn = %d, want 400: %s", rec.Code, rec.Body.String())
	}

	// Single short turn whose tool footer pushes prompt over acpMaxPromptBytes spills footer into systemPromptAppend.
	_ = os.WriteFile(logPath, nil, 0o600)
	withTools := `{"model":"claude-sonnet-5-5","tools":[{"name":"VeryLongToolNameAlpha","input_schema":{"type":"object"}},{"name":"VeryLongToolNameBeta","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"short"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(withTools)))
	if rec.Code != http.StatusOK {
		t.Fatalf("spilled tool footer turn = %d: %s", rec.Code, rec.Body.String())
	}
	rpcLog, _ = os.ReadFile(logPath)
	if !strings.Contains(string(rpcLog), "Anthropic API Bridge Reminder") {
		t.Fatalf("expected spilled tool footer in session/new meta:\n%s", rpcLog)
	}

	// Multi-turn oversized history + oversized tool footer spills both into systemPromptAppend.
	_ = os.WriteFile(logPath, nil, 0o600)
	multiTools := `{"model":"claude-sonnet-5-5","tools":[{"name":"VeryLongToolNameAlpha","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"` + big + `"},{"role":"assistant","content":"ok"},{"role":"user","content":"short"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(multiTools)))
	if rec.Code != http.StatusOK {
		t.Fatalf("multi-turn spilled tool footer = %d: %s", rec.Code, rec.Body.String())
	}
	rpcLog, _ = os.ReadFile(logPath)
	if !strings.Contains(string(rpcLog), "Prior conversation history") || !strings.Contains(string(rpcLog), "Anthropic API Bridge Reminder") {
		t.Fatalf("expected both history and tool footer in session/new meta:\n%s", rpcLog)
	}
}

func TestCountTokensCalibrationAndCJKWeight(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Baseline estimator weights CJK and JSON heavier than naive bytes/4.
	cjk := strings.Repeat("中", 100) // 300 UTF-8 bytes; naive bytes/4 = 75
	if got := estimateTokens(cjk, nil); got < 140 {
		t.Fatalf("CJK estimateTokens = %d, want >= 140", got)
	}
	js := `{"a":{"b":[1,2,3],"c":"d"}}`
	if got := estimateTokens(js, nil); got <= len(js)/4 {
		t.Fatalf("JSON estimateTokens = %d, want > %d", got, len(js)/4)
	}

	// Live turn populates cachedSession.usedTokens=150 from usage_update.used.
	s := &Server{Backend: testBackend(), Binary: fakeCLI(t, acpFakeScript("Reply one", "", false))}
	defer s.Close()
	h := s.Handler()

	t1 := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"first question"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(t1)))
	if rec.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d: %s", rec.Code, rec.Body.String())
	}

	// Exact prefix count_tokens returns calibrated 150.
	exact := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"first question"},{"role":"assistant","content":[{"type":"text","text":"Reply one"}]}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(exact)))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"input_tokens":150}` {
		t.Fatalf("exact calibrated count_tokens = %d %s, want 150", rec.Code, rec.Body.String())
	}

	// Follow-up delta count_tokens returns 150 + delta estimate (> 150).
	follow := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"first question"},{"role":"assistant","content":[{"type":"text","text":"Reply one"}]},{"role":"user","content":"follow up message"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(follow)))
	if rec.Code != http.StatusOK {
		t.Fatalf("follow count_tokens = %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.InputTokens <= 150 {
		t.Fatalf("follow calibrated input_tokens = %d (err=%v), want > 150", out.InputTokens, err)
	}
}

func TestNormalizeACPUsage(t *testing.T) {
	t.Parallel()
	// Inclusive inputTokens (includes cacheRead) + separate thoughtTokens.
	in, out, cr, cw, th := normalizeACPUsage(acpUsage{
		InputTokens:      120,
		OutputTokens:     40,
		CachedReadTokens: 20,
		ThoughtTokens:    10,
	}, 170)
	if in != 100 || out != 50 || cr != 20 || cw != 0 || th != 10 {
		t.Fatalf("inclusive+separate = (%d,%d,%d,%d,%d)", in, out, cr, cw, th)
	}

	// Exclusive inputTokens (input + cached + output == usedTokens) + included thoughtTokens.
	in, out, cr, _, _ = normalizeACPUsage(acpUsage{
		InputTokens:      100,
		OutputTokens:     50,
		CachedReadTokens: 20,
		ThoughtTokens:    10,
	}, 170)
	if in != 100 || out != 50 || cr != 20 {
		t.Fatalf("exclusive+included = (%d,%d,%d)", in, out, cr)
	}
}
