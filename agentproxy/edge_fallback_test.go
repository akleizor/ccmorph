package agentproxy

import (
	"encoding/json"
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

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestEdgeSwitchedProfile429FallsBackToRouteAndRecoversAfterCooldown(t *testing.T) {
	clk := newTestClock()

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
		e.Now = clk.Now
		e.handoffs.mu.Lock()
		e.handoffs.handoff["agy"] = endpoint{
			upstream: agySrv.URL,
			key:      "agy-key",
			tiers:    map[string]string{"opus": "gemini-4-neon-medium", "haiku": "gemini-4-hydrogen-low"},
		}
		e.handoffs.mu.Unlock()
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
	rig.e.served.load(servedPath(rig.e.bridge(), rig.e.Parent), rig.e.ParentStarted)
	if rig.e.served.turns != 3 || rig.e.served.misses != 0 {
		t.Fatalf("served = turns:%d misses:%d, want turns=3 misses=0", rig.e.served.turns, rig.e.served.misses)
	}

	// Turn 4: after cooldown expires and agy recovers, a new turn resumes on agy.
	agyStatus.Store(http.StatusOK)
	clk.Advance(fallbackCooldown + time.Second)
	if code, _ := rig.post(t, "/v1/messages", "cse_fb", "", "gemini-4-neon", "turn 4"); code != http.StatusOK {
		t.Fatalf("turn 4: got %d, want 200", code)
	}
	if agyHits.Load() != 3 {
		t.Fatalf("turn 4 after cooldown should resume agy (hits=%d)", agyHits.Load())
	}
	rig.quiet(t, rig.route, "route untouched after agy recovers")
}

func TestEdgeFreshHandoffClearsQuotaBackoff(t *testing.T) {
	clk := newTestClock()
	dir := t.TempDir()
	e := NewEdge(&Edge{
		Inference:     filepath.Join(dir, "inference"),
		Parent:        os.Getpid(),
		ParentStarted: "start-1",
		Now:           clk.Now,
	})
	e.backoff.noteAndLog("agy", "claude-sonnet-5-5-high", "60", http.StatusTooManyRequests, e.now(), e.logf)
	e.backoff.noteAndLog("agy", "gemini-4-neon-medium", "60", http.StatusTooManyRequests, e.now(), e.logf)
	if !e.backoff.isBackedOff("agy", "claude-sonnet-5-5-high", clk.Now()) || !e.backoff.isBackedOff("agy", "gemini-4-neon-medium", clk.Now()) {
		t.Fatal("expected agy models to be backed off")
	}
	write(t, filepath.Join(dir, "switch-agy.json"), handoff("http://127.0.0.1:51010", "new-key", "h1", os.Getpid(), "start-1"))
	e.handoffs.take(e, "agy")
	if e.backoff.isBackedOff("agy", "claude-sonnet-5-5-high", clk.Now()) || e.backoff.isBackedOff("agy", "gemini-4-neon-medium", clk.Now()) {
		t.Fatal("fresh handoff must clear all prior per-model quota backoffs for profile")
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

	clk := newTestClock()
	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.Now = clk.Now
		e.handoffs.mu.Lock()
		e.handoffs.handoff["agy"] = endpoint{upstream: agySrv.URL, key: "agy-key"}
		e.handoffs.mu.Unlock()
	})
	rig.p.opts.Profile = "llmgate"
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
	if !rig.e.backoff.isBackedOff("agy", "gemini-4-neon", clk.Now()) {
		t.Fatal("agy should still be backed off even when route fallback is budget-blocked")
	}
}

func TestParseSwitchChain(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"route", []string{"route"}},
		{"account", []string{"account"}},
		{"agy", []string{"agy", "route"}},
		{"agy,codex", []string{"agy", "codex", "route"}},
		{" agy , codex , ds ", []string{"agy", "codex", "ds", "route"}},
		{"agy,codex,agy", []string{"agy", "codex", "route"}},
		{"agy,route,codex", []string{"agy", "route"}},
		{"agy,account,codex", []string{"agy", "codex", "route"}},
		{"agy,,codex", nil},
		{"bad!word", nil},
	}
	for _, tc := range cases {
		if got := parseSwitchChain(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseSwitchChain(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestEdgeMultiLevelFallbackCascadesAndRecoversInOrder(t *testing.T) {
	clk := newTestClock()

	type mockTarget struct {
		status     atomic.Int32
		hits       atomic.Int32
		mu         sync.Mutex
		retryAfter string
		models     []string
		keys       []string
		srv        *httptest.Server
	}
	newMock := func(name string) *mockTarget {
		m := &mockTarget{}
		m.status.Store(http.StatusOK)
		m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.hits.Add(1)
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			m.mu.Lock()
			if mod, _ := b["model"].(string); mod != "" {
				m.models = append(m.models, mod)
			}
			m.keys = append(m.keys, r.Header.Get("x-api-key"))
			ra := m.retryAfter
			m.mu.Unlock()
			code := int(m.status.Load())
			w.Header().Set("Content-Type", "application/json")
			if code == http.StatusTooManyRequests {
				if ra != "" {
					w.Header().Set("Retry-After", ra)
				}
				w.WriteHeader(code)
				w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"quota exhausted"}}`))
				return
			}
			w.WriteHeader(code)
			w.Write([]byte(`{"id":"` + name + `-ok"}`))
		}))
		t.Cleanup(m.srv.Close)
		return m
	}

	agy := newMock("agy")
	codex := newMock("codex")

	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.Tiers = map[string]string{"opus": "gemini-4-neon"}
		e.Parent = os.Getpid()
		e.ParentStarted = "multi-start"
		e.Now = clk.Now
		e.handoffs.mu.Lock()
		e.handoffs.handoff["agy"] = endpoint{
			upstream: agy.srv.URL,
			key:      "agy-key",
			tiers:    map[string]string{"opus": "gemini-4-neon-medium"},
		}
		e.handoffs.handoff["codex"] = endpoint{
			upstream: codex.srv.URL,
			key:      "codex-key",
			tiers:    map[string]string{"opus": "gpt-5.6-sol"},
		}
		e.handoffs.mu.Unlock()
	})
	rig.word(t, "agy,codex")

	// Turn 1: agy healthy -> served by agy.
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t1"); code != http.StatusOK {
		t.Fatalf("t1: got %d, want 200", code)
	}
	if agy.hits.Load() != 1 || codex.hits.Load() != 0 {
		t.Fatalf("t1: agy=%d codex=%d", agy.hits.Load(), codex.hits.Load())
	}

	// Turn 2: agy 429 -> transparently cascades to codex with codex's tier model & key.
	agy.status.Store(http.StatusTooManyRequests)
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t2"); code != http.StatusOK {
		t.Fatalf("t2: got %d, want 200 via codex", code)
	}
	if agy.hits.Load() != 2 || codex.hits.Load() != 1 {
		t.Fatalf("t2: agy=%d codex=%d", agy.hits.Load(), codex.hits.Load())
	}
	codex.mu.Lock()
	gotCodexModel, gotCodexKey := codex.models[0], codex.keys[0]
	codex.mu.Unlock()
	if gotCodexModel != "gpt-5.6-sol" || gotCodexKey != "codex-key" {
		t.Fatalf("t2 codex got model=%q key=%q, want gpt-5.6-sol / codex-key", gotCodexModel, gotCodexKey)
	}
	rig.quiet(t, rig.route, "route untouched while codex healthy")

	// Turn 3 (mid-loop tool_result while agy backed off): goes straight to codex.
	midLoop := []byte(`{"model":"gemini-4-neon","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	if code, _ := rig.send(t, "/v1/messages", "cse_m", "", midLoop, nil); code != http.StatusOK {
		t.Fatalf("t3: got %d, want 200", code)
	}
	if agy.hits.Load() != 2 || codex.hits.Load() != 2 {
		t.Fatalf("t3: agy=%d codex=%d", agy.hits.Load(), codex.hits.Load())
	}

	// Turn 4: codex also returns 429 -> cascades to base route.
	codex.status.Store(http.StatusTooManyRequests)
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t4"); code != http.StatusOK {
		t.Fatalf("t4: got %d, want 200 via route", code)
	}
	if agy.hits.Load() != 2 || codex.hits.Load() != 3 {
		t.Fatalf("t4: agy=%d codex=%d", agy.hits.Load(), codex.hits.Load())
	}
	g4 := rig.expect(t, rig.route, "t4 fallback to route")
	if gotModel, _ := g4.body["model"].(string); gotModel != "gemini-4-neon" || g4.key != "route-key" {
		t.Fatalf("t4 route got model=%q key=%q", gotModel, g4.key)
	}
	rig.quiet(t, rig.first, "multi-fallback must never touch Anthropic first-party")

	// Turn 5: both agy & codex backed off -> goes straight to route without touching either.
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t5"); code != http.StatusOK {
		t.Fatalf("t5: got %d, want 200", code)
	}
	if agy.hits.Load() != 2 || codex.hits.Load() != 3 {
		t.Fatalf("t5: neither backed-off profile should be hit (agy=%d codex=%d)", agy.hits.Load(), codex.hits.Load())
	}
	rig.expect(t, rig.route, "t5 straight to route")

	// Zero misses recorded across all 5 turns.
	rig.e.served.load(servedPath(rig.e.bridge(), rig.e.Parent), rig.e.ParentStarted)
	if rig.e.served.turns != 5 || rig.e.served.misses != 0 {
		t.Fatalf("served = turns:%d misses:%d, want turns=5 misses=0", rig.e.served.turns, rig.e.served.misses)
	}

	// Single-turn double 429 cascade: after cooldown expires, both agy & codex return 429 on Turn 6 -> lands on route in one turn.
	// Give codex a shorter Retry-After than agy's default fallbackCooldown so recovery order is driven solely by the injected clock.
	codex.mu.Lock()
	codex.retryAfter = "60"
	codex.mu.Unlock()
	clk.Advance(fallbackCooldown + time.Second)
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t6"); code != http.StatusOK {
		t.Fatalf("t6 double cascade: got %d, want 200", code)
	}
	if agy.hits.Load() != 3 || codex.hits.Load() != 4 {
		t.Fatalf("t6 double cascade should try agy then codex then route (agy=%d codex=%d)", agy.hits.Load(), codex.hits.Load())
	}
	rig.expect(t, rig.route, "t6 double cascade landed on route")

	// Recovery in priority order: codex expires before agy -> resumes codex; then agy expires -> resumes agy.
	agy.status.Store(http.StatusOK)
	codex.status.Store(http.StatusOK)
	clk.Advance(61 * time.Second)
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t7"); code != http.StatusOK {
		t.Fatalf("t7: got %d, want 200 via codex", code)
	}
	if agy.hits.Load() != 3 || codex.hits.Load() != 5 {
		t.Fatalf("t7 should resume codex while agy still backed off (agy=%d codex=%d)", agy.hits.Load(), codex.hits.Load())
	}

	clk.Advance(fallbackCooldown)
	if code, _ := rig.post(t, "/v1/messages", "cse_m", "", "gemini-4-neon", "t8"); code != http.StatusOK {
		t.Fatalf("t8: got %d, want 200 via agy", code)
	}
	if agy.hits.Load() != 4 || codex.hits.Load() != 5 {
		t.Fatalf("t8 should resume primary agy after cooldown (agy=%d codex=%d)", agy.hits.Load(), codex.hits.Load())
	}
}

func TestEdgeMultiLevelFallbackSkipsOverBudgetIntermediate(t *testing.T) {
	confDir := t.TempDir()
	write(t, filepath.Join(confDir, "codex.conf"), []byte("type=token\nmonthly_budget_usd=50\n"))
	write(t, filepath.Join(confDir, "llmgate.conf"), []byte("type=token\nmonthly_budget_usd=500\n"))

	agySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"quota exhausted"}}`))
	}))
	t.Cleanup(agySrv.Close)

	var codexHits atomic.Int32
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codexHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(codexSrv.Close)

	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.handoffs.mu.Lock()
		e.handoffs.handoff["agy"] = endpoint{upstream: agySrv.URL, key: "agy-key"}
		e.handoffs.handoff["codex"] = endpoint{upstream: codexSrv.URL, key: "codex-key"}
		e.handoffs.mu.Unlock()
	})
	rig.p.opts.Profile = "llmgate"
	rig.p.budget = &BudgetGate{
		ConfDir:   confDir,
		ReadLimit: readConfBudget,
		ReadSpend: func(prof string) (float64, error) {
			if prof == "codex" {
				return 60, nil
			}
			return 10, nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) },
	}
	rig.word(t, "agy,codex")

	if code, _ := rig.post(t, "/v1/messages", "cse_skip", "", "route-opus", "hi"); code != http.StatusOK {
		t.Fatalf("got %d, want 200 via route after skipping over-budget codex", code)
	}
	if codexHits.Load() != 0 {
		t.Fatalf("over-budget intermediate codex should not be hit (hits=%d)", codexHits.Load())
	}
	rig.expect(t, rig.route, "fallback landed on under-budget route")
	rig.quiet(t, rig.first, "must never hit Anthropic")
}

func TestEdgePerModelQuotaCooldownIsolatesModelsOnSameProfile(t *testing.T) {
	var sonnet429 atomic.Bool
	sonnet429.Store(true)
	var sonnetHits, neonHits, haikuHits atomic.Int32

	agySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m, _ := body["model"].(string)
		switch m {
		case "claude-sonnet-5-5-high":
			sonnetHits.Add(1)
			if sonnet429.Load() {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"claude pool exhausted"}}`))
				return
			}
		case "gemini-4-neon-medium":
			neonHits.Add(1)
		case "gemini-4-hydrogen-low":
			haikuHits.Add(1)
		default:
			t.Errorf("unexpected model sent to agy: %q", m)
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":"msg_agy","type":"message","content":[]}`))
	}))
	t.Cleanup(agySrv.Close)

	clk := newTestClock()
	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.Now = clk.Now
		e.handoffs.mu.Lock()
		e.handoffs.handoff["agy"] = endpoint{
			upstream: agySrv.URL,
			key:      "agy-key",
			tiers: map[string]string{
				"opus":   "gemini-4-neon-medium",
				"sonnet": "claude-sonnet-5-5-high",
				"haiku":  "gemini-4-hydrogen-low",
			},
		}
		e.handoffs.mu.Unlock()
	})
	rig.word(t, "agy")

	// Turn 1: sonnet hits agy -> 429 -> replays on base route and backs off ONLY (agy, claude-sonnet-5-5-high).
	if code, _ := rig.post(t, "/v1/messages", "cse_pm1", "", "claude-sonnet-5-5", "sonnet 1"); code != http.StatusOK {
		t.Fatalf("turn 1 sonnet: got %d, want 200 via fallback", code)
	}
	if sonnetHits.Load() != 1 {
		t.Fatalf("sonnetHits = %d, want 1", sonnetHits.Load())
	}
	rig.expect(t, rig.route, "turn 1 sonnet fell back to route")

	// Turn 2: another sonnet turn during cooldown skips agy straight to route.
	if code, _ := rig.post(t, "/v1/messages", "cse_pm2", "", "claude-sonnet-5-5", "sonnet 2"); code != http.StatusOK {
		t.Fatalf("turn 2 sonnet: got %d, want 200 via route", code)
	}
	if sonnetHits.Load() != 1 {
		t.Fatalf("sonnet during cooldown must not hit agy (hits=%d)", sonnetHits.Load())
	}
	rig.expect(t, rig.route, "turn 2 sonnet skipped backed-off agy")

	// Turn 3: opus (gemini-4-neon-medium) on the SAME agy profile is NOT backed off -> stays on agy!
	if code, _ := rig.post(t, "/v1/messages", "cse_pm3", "", "claude-opus-5-5", "opus 1"); code != http.StatusOK {
		t.Fatalf("turn 3 opus: got %d, want 200 via agy", code)
	}
	if neonHits.Load() != 1 {
		t.Fatalf("opus (neon) should stay on agy while sonnet is backed off (neonHits=%d)", neonHits.Load())
	}
	rig.quiet(t, rig.route, "opus must not spill over to route")

	// Turn 4: haiku (gemini-4-hydrogen-low) on the SAME agy profile is also NOT backed off -> stays on agy!
	if code, _ := rig.post(t, "/v1/messages", "cse_pm4", "", "claude-haiku-5-5", "haiku 1"); code != http.StatusOK {
		t.Fatalf("turn 4 haiku: got %d, want 200 via agy", code)
	}
	if haikuHits.Load() != 1 {
		t.Fatalf("haiku (hydrogen) should stay on agy while sonnet is backed off (haikuHits=%d)", haikuHits.Load())
	}
	rig.quiet(t, rig.route, "haiku must not spill over to route")

	// Turn 5: once sonnet's cooldown expires and agy recovers, sonnet resumes on agy.
	sonnet429.Store(false)
	clk.Advance(121 * time.Second)
	if code, _ := rig.post(t, "/v1/messages", "cse_pm5", "", "claude-sonnet-5-5", "sonnet 3"); code != http.StatusOK {
		t.Fatalf("turn 5 sonnet recovery: got %d, want 200 via agy", code)
	}
	if sonnetHits.Load() != 2 {
		t.Fatalf("sonnet after cooldown should resume agy (hits=%d)", sonnetHits.Load())
	}
	rig.quiet(t, rig.route, "route untouched after sonnet recovers")
}

func TestStrictEdgePick429DoesNotFallBackToRoute(t *testing.T) {
	var agyHits atomic.Int32
	agySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agyHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"quota"}}`))
	}))
	t.Cleanup(agySrv.Close)

	rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
		e.handoffs.mu.Lock()
		e.handoffs.handoff["agy"] = endpoint{upstream: agySrv.URL, key: "agy-key"}
		e.handoffs.mu.Unlock()
	})
	rig.word(t, "route")

	marked := stagePick(t, rig.e.AgentsDir(), "s1", "Explicit carbon check", Pick{Word: "agy", Model: "gemini-4-carbon", Strict: true})
	code, hdr := rig.post(t, "/v1/messages", "s1", "strict-429-1", "claude-opus-5-5", marked)
	if code != http.StatusTooManyRequests {
		t.Fatalf("strict pick 429: got %d, want 429", code)
	}
	if !strings.Contains(string(rig.lastBody), `"message":"quota"`) {
		t.Fatalf("strict pick 429 body truncated or lost: %q", rig.lastBody)
	}
	if hdr.Get("X-Should-Retry") != "" {
		t.Fatalf("plain quota 429 should not stamp X-Should-Retry, got %q", hdr.Get("X-Should-Retry"))
	}
	if agyHits.Load() != 1 {
		t.Fatalf("expected 1 hit on agy, got %d", agyHits.Load())
	}
	rig.quiet(t, rig.route, "strict pick 429 must never fall back to base route")
	rig.quiet(t, rig.first, "strict pick 429 must never fall back to account")
}

func TestEdgeSwitchedProfileBalanceExhaustedFallsBackProfileWide(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		gzipBody bool
	}{
		{
			name:   "http-402",
			status: http.StatusPaymentRequired,
			body:   `{"type":"error","error":{"type":"billing_error","message":"payment required"}}`,
		},
		{
			name:   "http-429-insufficient-balance",
			status: http.StatusTooManyRequests,
			body:   `{"type":"error","error":{"type":"rate_limit_error","message":"insufficient balance"}}`,
		},
		{
			name:     "http-429-gzip-insufficient-balance",
			status:   http.StatusTooManyRequests,
			body:     `{"type":"error","error":{"type":"rate_limit_error","message":"insufficient balance"}}`,
			gzipBody: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := newTestClock()
			var fail atomic.Bool
			fail.Store(true)
			var gwHits atomic.Int32
			gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gwHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				if fail.Load() {
					payload := []byte(tc.body)
					if tc.gzipBody {
						w.Header().Set("Content-Encoding", "gzip")
						payload = encodeBody(payload, gzipCoding)
					}
					w.WriteHeader(tc.status)
					w.Write(payload)
					return
				}
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(`{"id":"gw-ok"}`))
			}))
			t.Cleanup(gwSrv.Close)

			rig := newEdgeRig(t, func(e *Edge, _ *edgeRig) {
				e.Tiers = map[string]string{"opus": "route-opus", "haiku": "route-haiku"}
				e.Parent = os.Getpid()
				e.ParentStarted = "test-start"
				e.Now = clk.Now
				e.handoffs.mu.Lock()
				e.handoffs.handoff["gw"] = endpoint{
					upstream: gwSrv.URL,
					key:      "gw-key",
					tiers:    map[string]string{"opus": "gw-opus", "haiku": "gw-haiku"},
				}
				e.handoffs.mu.Unlock()
			})
			rig.word(t, "gw")

			// Turn 1: opus hits gw -> balance error -> transparently falls back to route.
			if code, _ := rig.post(t, "/v1/messages", "cse_bal1", "", "claude-opus-5-5", "turn 1"); code != http.StatusOK {
				t.Fatalf("turn 1: got %d, want 200 via route fallback", code)
			}
			if gwHits.Load() != 1 {
				t.Fatalf("turn 1: gwHits=%d, want 1", gwHits.Load())
			}
			rig.expect(t, rig.route, "turn 1 fallback on route")

			// Turn 2: a DIFFERENT tier (haiku) on the same profile must also skip gw
			// during the profile-wide cooldown instead of slamming the empty account.
			if code, _ := rig.post(t, "/v1/messages", "cse_bal2", "", "claude-haiku-5-5", "turn 2"); code != http.StatusOK {
				t.Fatalf("turn 2: got %d, want 200 via route during profile-wide cooldown", code)
			}
			if gwHits.Load() != 1 {
				t.Fatalf("turn 2: haiku should skip profile-wide backed-off gw (gwHits=%d)", gwHits.Load())
			}
			rig.expect(t, rig.route, "turn 2 served on route while gw cooled down")

			// Turn 3: after cooldown expires and gw recovers, traffic resumes on gw.
			fail.Store(false)
			clk.Advance(fallbackCooldown + time.Second)
			if code, _ := rig.post(t, "/v1/messages", "cse_bal3", "", "claude-haiku-5-5", "turn 3"); code != http.StatusOK {
				t.Fatalf("turn 3: got %d, want 200 via recovered gw", code)
			}
			if gwHits.Load() != 2 {
				t.Fatalf("turn 3: gw should resume after cooldown (gwHits=%d)", gwHits.Load())
			}
			rig.quiet(t, rig.route, "route untouched after gw recovers")

			// Turn 4: strict pick on balance error never falls back, keeps full body,
			// and stamps X-Should-Retry: false so the SDK does not retry loops.
			fail.Store(true)
			marked := stagePick(t, rig.e.AgentsDir(), "cse_strict", "strict balance", Pick{Word: "gw", Model: "gw-opus", Strict: true})
			code, hdr := rig.post(t, "/v1/messages", "cse_strict", "strict-bal-1", "claude-opus-5-5", marked)
			if code != tc.status {
				t.Fatalf("strict pick: got %d, want %d", code, tc.status)
			}
			if string(rig.lastBody) != tc.body {
				t.Fatalf("strict pick body = %q, want %q", rig.lastBody, tc.body)
			}
			if hdr.Get("X-Should-Retry") != "false" {
				t.Fatalf("strict pick X-Should-Retry = %q, want false", hdr.Get("X-Should-Retry"))
			}
			rig.quiet(t, rig.route, "strict pick balance error must never fall back to route")
		})
	}
}
