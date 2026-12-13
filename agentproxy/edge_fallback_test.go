package agentproxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEdgeSwitchedProfile429FallsBackToRouteAndRecoversAfterCooldown(t *testing.T) {
	oldCD, oldMin := fallbackCooldown, minFallbackCooldown
	fallbackCooldown = 120 * time.Millisecond
	minFallbackCooldown = 10 * time.Millisecond
	t.Cleanup(func() {
		fallbackCooldown = oldCD
		minFallbackCooldown = oldMin
	})

	var agyStatus atomic.Int32
	agyStatus.Store(http.StatusOK)
	var agyHits atomic.Int32
	var agyModels []string
	agySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agyHits.Add(1)
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		if m, _ := b["model"].(string); m != "" {
			agyModels = append(agyModels, m)
		}
		code := int(agyStatus.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code == http.StatusTooManyRequests {
			w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Individual quota reached."}}`))
			return
		}
		w.Write([]byte(`{"id":"agy-ok"}`))
	}))
	t.Cleanup(agySrv.Close)

	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.Tiers = map[string]string{"opus": "gemini-4-neon", "haiku": "deepseek-v4.1-flash"}
		e.Parent = os.Getpid()
		e.ParentStarted = "test-start"
		e.mu.Lock()
		e.handoff["agy"] = endpoint{
			upstream: agySrv.URL,
			key:      "agy-key",
			tiers:    map[string]string{"opus": "gemini-4-neon-medium", "haiku": "gemini-4-hydrogen-low"},
		}
		e.mu.Unlock()
	})
	rig.word(t, "agy")

	// Turn 1: agy is healthy -> served by agy with agy's tier model.
	if code, _ := rig.post(t, "/v1/messages", "cse_fb", "", "gemini-4-neon", "turn 1"); code != http.StatusOK {
		t.Fatalf("turn 1: got %d, want 200", code)
	}
	if agyHits.Load() != 1 || len(agyModels) != 1 || agyModels[0] != "gemini-4-neon-medium" {
		t.Fatalf("turn 1: agyHits=%d models=%v", agyHits.Load(), agyModels)
	}
	rig.quiet(t, rig.route, "route untouched while agy healthy")

	// Turn 2: agy returns 429 mid-session -> transparently replayed on route with route's model & key.
	agyStatus.Store(http.StatusTooManyRequests)
	if code, _ := rig.post(t, "/v1/messages", "cse_fb", "", "gemini-4-neon", "turn 2"); code != http.StatusOK {
		t.Fatalf("turn 2: got %d, want 200 via route fallback", code)
	}
	if agyHits.Load() != 2 {
		t.Fatalf("turn 2: agy should have been tried once (got %d total)", agyHits.Load())
	}
	g2 := rig.expect(t, rig.route, "turn 2 fallback on route")
	if gotModel, _ := g2.body["model"].(string); gotModel != "gemini-4-neon" {
		t.Fatalf("turn 2 fallback model = %q, want gemini-4-neon (un-mutated route tier)", gotModel)
	}
	if g2.key != "route-key" || strings.Contains(g2.auth, "agy-key") {
		t.Fatalf("turn 2 fallback leaked agy credential: key=%q auth=%q", g2.key, g2.auth)
	}
	rig.quiet(t, rig.first, "fallback must never reach Anthropic first party")

	// Turn 3 (inside cooldown, even as a mid-loop tool_result continuation): goes straight to route without touching agy.
	midLoopBody := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	if code, _ := rig.send(t, "/v1/messages", "cse_fb", "", midLoopBody, nil); code != http.StatusOK {
		t.Fatalf("turn 3: got %d, want 200", code)
	}
	if agyHits.Load() != 2 {
		t.Fatalf("turn 3 inside cooldown must not hit agy (hits=%d)", agyHits.Load())
	}
	g3 := rig.expect(t, rig.route, "turn 3 during cooldown")
	if gotModel, _ := g3.body["model"].(string); gotModel != "gemini-4-neon" {
		t.Fatalf("turn 3 model = %q, want gemini-4-neon", gotModel)
	}

	// Verify served.<pid>.json recorded zero misses (quota fallback is intentional, not a broken handoff).
	rig.e.loadServed()
	if rig.e.served.turns != 3 || rig.e.served.misses != 0 {
		t.Fatalf("served = turns:%d misses:%d, want turns=3 misses=0", rig.e.served.turns, rig.e.served.misses)
	}

	// Turn 4: after cooldown expires and agy recovers, a new turn resumes on agy.
	agyStatus.Store(http.StatusOK)
	time.Sleep(150 * time.Millisecond)
	if code, _ := rig.post(t, "/v1/messages", "cse_fb", "", "gemini-4-neon", "turn 4"); code != http.StatusOK {
		t.Fatalf("turn 4: got %d, want 200", code)
	}
	if agyHits.Load() != 3 {
		t.Fatalf("turn 4 after cooldown should resume agy (hits=%d)", agyHits.Load())
	}
	rig.quiet(t, rig.route, "route untouched after agy recovers")
}

func TestEdgeFreshHandoffClearsQuotaBackoff(t *testing.T) {
	dir := t.TempDir()
	e := NewEdge(&Edge{
		Inference:     filepath.Join(dir, "inference"),
		Parent:        os.Getpid(),
		ParentStarted: "start-1",
	})
	e.noteQuotaBackoff("agy", "60", "", "")
	if !e.isBackedOff("agy", time.Now()) {
		t.Fatal("expected agy to be backed off")
	}
	write(t, filepath.Join(dir, "switch-agy.json"), handoff("http://127.0.0.1:51010", "new-key", "h1", os.Getpid(), "start-1"))
	e.Take("agy")
	if e.isBackedOff("agy", time.Now()) {
		t.Fatal("fresh handoff must clear prior quota backoff")
	}
}

func TestEdgeRoute429DoesNotLoopOrFallBackToAccount(t *testing.T) {
	var routeHits atomic.Int32
	routeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routeHits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"route busy"}}`))
	}))
	t.Cleanup(routeSrv.Close)

	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		u := e.Upstream
		parsed, _ := u.Parse(routeSrv.URL)
		e.Upstream = parsed
	})
	rig.word(t, "route")

	if code, _ := rig.post(t, "/v1/messages", "cse_r429", "", "route-opus", "hi"); code != http.StatusTooManyRequests {
		t.Fatalf("route 429: got %d, want 429", code)
	}
	if routeHits.Load() != 1 {
		t.Fatalf("route 429 must not retry recursively (hits=%d)", routeHits.Load())
	}
	rig.quiet(t, rig.first, "route 429 must never fall back to Anthropic account")
}

func TestParseRetryAfterClampsBounds(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	if got := parseRetryAfter("", now); got != fallbackCooldown {
		t.Fatalf("empty: got %v, want %v", got, fallbackCooldown)
	}
	if got := parseRetryAfter("2", now); got != minFallbackCooldown {
		t.Fatalf("too small: got %v, want %v", got, minFallbackCooldown)
	}
	if got := parseRetryAfter("120", now); got != 120*time.Second {
		t.Fatalf("120s: got %v, want 120s", got)
	}
	if got := parseRetryAfter("999999", now); got != maxFallbackCooldown {
		t.Fatalf("too large: got %v, want %v", got, maxFallbackCooldown)
	}
	dateHdr := now.Add(3 * time.Minute).Format(http.TimeFormat)
	if got := parseRetryAfter(dateHdr, now); got != 3*time.Minute {
		t.Fatalf("http date: got %v, want 3m", got)
	}
}

func TestEdgeQuotaFallbackBlockedByRouteBudget(t *testing.T) {
	confDir := t.TempDir()
	write(t, filepath.Join(confDir, "llmgate.conf"), []byte("type=token\nmonthly_budget_usd=100\n"))

	agySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Individual quota reached."}}`))
	}))
	t.Cleanup(agySrv.Close)

	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.mu.Lock()
		e.handoff["agy"] = endpoint{upstream: agySrv.URL, key: "agy-key"}
		e.mu.Unlock()
	})
	rig.p.Profile = "llmgate"
	rig.p.budget = &BudgetGate{
		ConfDir:   confDir,
		ReadLimit: readConfBudget,
		ReadSpend: func(string) (float64, error) { return 150, nil },
		Now:       func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) },
	}
	rig.word(t, "agy")

	req, err := http.NewRequest("POST", "https://api.anthropic.com/v1/messages",
		strings.NewReader(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SessionHeader, "cse_budget")
	resp, err := rig.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("status=%d x-should-retry=%q err=%+v", resp.StatusCode, resp.Header.Get("x-should-retry"), body.Error)
	}
	if !strings.Contains(body.Error.Message, "monthly budget cap reached") {
		t.Fatalf("expected budget cap error, got: %+v", body.Error)
	}
	rig.quiet(t, rig.route, "over-budget route should not be hit")
	rig.quiet(t, rig.first, "over-budget fallback must never hit Anthropic")
	if !rig.e.isBackedOff("agy", time.Now()) {
		t.Fatal("agy should still be backed off even when route fallback is budget-blocked")
	}
}
