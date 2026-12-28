package agyadapter

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestACPInMemorySessionContinuationAndPermissionDenial(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	logPath := filepath.Join(t.TempDir(), "rpc.log")
	t.Setenv("AGY_TEST_LOG", logPath)

	s := &Server{Agy: fakeAgy(t, acpFakeScript("Reply one", "", true))}
	defer s.Close()
	h := s.Handler()

	// Turn 1 opens sess-1 and denies agy's permission request.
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
	t.Setenv("AGY_TEST_LOG", logPath)
	s := &Server{Agy: fakeAgy(t, acpFakeScript("seeded ok", "", false))}
	defer s.Close()
	h := s.Handler()

	// Multi-turn history > 120 bytes, latest turn small -> prior history seeds systemPrompt.append.
	big := strings.Repeat("x", 150)
	body := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + big + `"},{"role":"assistant","content":"ok"},{"role":"user","content":"short"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("seeded turn = %d: %s", rec.Code, rec.Body.String())
	}
	rpcLog, _ := os.ReadFile(logPath)
	if !strings.Contains(string(rpcLog), "Prior conversation history") {
		t.Fatalf("expected seeded history in session/new systemPrompt.append:\n%s", rpcLog)
	}

	// Single oversized message cannot be seeded -> HTTP 400.
	single := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + big + `"}]}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(single)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized single turn = %d, want 400: %s", rec.Code, rec.Body.String())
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

func TestSyncAuthSymlinkMirrorsNewerRegularFileBack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src.json")
	dst := filepath.Join(dir, "dst.json")

	oldTime := time.Now().Add(-time.Hour)
	if err := os.WriteFile(src, []byte(`{"token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(src, oldTime, oldTime)
	if err := os.WriteFile(dst, []byte(`{"token":"refreshed"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	changed, err := syncAuthSymlink(src, dst)
	if err != nil || !changed {
		t.Fatalf("syncAuthSymlink = (%v, %v)", changed, err)
	}
	gotSrc, _ := os.ReadFile(src)
	if string(gotSrc) != `{"token":"refreshed"}` {
		t.Fatalf("src not updated: %q", gotSrc)
	}
	target, err := os.Readlink(dst)
	if err != nil || target != src {
		t.Fatalf("dst symlink = (%q, %v), want %q", target, err, src)
	}
}
