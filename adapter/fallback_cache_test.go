package adapter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDialectOfMarksFallbackProvisionalAfterTransportFailure(t *testing.T) {
	ctx := withProbeHooks(context.Background(), probeHooks{
		post: func(_ context.Context, u string, _ map[string]any, _ map[string]string) (int, string) {
			switch {
			case strings.HasSuffix(u, "/v1/messages"):
				return 0, "connection reset by peer"
			case strings.HasSuffix(u, "/v1/responses"):
				return 400, "unsupported"
			case strings.HasSuffix(u, "/v1/chat/completions"):
				return 200, ""
			default:
				return 404, ""
			}
		},
	})

	dialect, _, status := dialectOf(ctx, "https://gw.example", "k", "gemini-4-carbon", true)
	if dialect != "chat" || status != 0 {
		t.Fatalf("got (%q, %d), want (chat, 0) so transport failure on /v1/messages is not permanently cached", dialect, status)
	}
}

func TestClassifyDoesNotCacheProvisionalFallback(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache.json")
	const base = "https://gw.example"
	calls := 0
	ctx := withProbeHooks(context.Background(), probeHooks{
		inventory: func(_ context.Context, _, _ string, _ *http.Client) ([]any, []string, error) {
			return []any{map[string]any{"id": "gemini-4-carbon"}}, []string{"gemini-4-carbon"}, nil
		},
		dialectOf: func(_ context.Context, _, _, _ string, _ bool) (string, string, int) {
			calls++
			if calls == 1 {
				return "chat", "", 0 // provisional after transport failure on /v1/messages
			}
			return "anthropic", "", 200
		},
		outputCap: func(_ context.Context, _, _, _, _ string) *int { return nil },
		reasons:   func(_ context.Context, _, _, _ string) bool { return false },
		recycles:  func(_ context.Context, _, _, _ string) bool { return false },
	})

	rows1, err := classifyCtx(ctx, base, "k", cache, "gemini-4-carbon", true)
	if err != nil || len(rows1) != 1 || rows1[0].Dialect != "chat" {
		t.Fatalf("first launch should still serve provisional chat: %+v err=%v", rows1, err)
	}
	if cached := cachedRows(base, cache); len(cached) != 0 {
		t.Fatalf("provisional fallback must not be cached: %+v", cached)
	}
	rows2, err := classifyCtx(ctx, base, "k", cache, "gemini-4-carbon", true)
	if err != nil || len(rows2) != 1 || rows2[0].Dialect != "anthropic" || calls != 2 {
		t.Fatalf("second launch should re-probe and upgrade to anthropic: %+v calls=%d err=%v", rows2, calls, err)
	}
	if cached := cachedRows(base, cache); len(cached) != 1 || cached[0].Dialect != "anthropic" {
		t.Fatalf("settled anthropic row should be cached: %+v", cached)
	}
}

func TestFallbackDialectCacheExpiresAfterTTLWhileAnthropicPersists(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache.json")
	const base = "https://gw.example"
	t0 := time.Unix(1_800_000_000, 0)
	swap(t, &nowFn, func() time.Time { return t0 })

	if err := writeCache(cache, base, []Row{
		{Model: "m-anthropic", Dialect: "anthropic", Status: 200, ProbedAt: t0.Unix()},
		{Model: "m-responses", Dialect: "responses", Status: 200, ProbedAt: t0.Unix()},
		{Model: "m-chat", Dialect: "chat", Status: 200, ProbedAt: t0.Unix()},
		{Model: "m-chat-nr", Dialect: "chat-noreason", Status: 200, ProbedAt: t0.Unix()},
		{Model: "m-legacy-chat", Dialect: "chat", Status: 200}, // no probed_at: re-probes once to upgrade, still stays in cachedRows
	}); err != nil {
		t.Fatal(err)
	}

	// Just before TTL: all 5 rows stay loaded; fresh chat rows are still valid while
	// legacy chat without probed_at is already eligible for one upgrade re-probe.
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL - time.Second) })
	before := cachedRows(base, cache)
	if len(before) != 5 {
		t.Fatalf("before TTL want 5 rows, got %d", len(before))
	}
	if sel, err := cachedSelection(base, cache, before, "m-chat"); err != nil || len(sel) != 5 {
		t.Fatalf("before TTL m-chat should hit cachedSelection, got %+v", sel)
	}
	if sel, err := cachedSelection(base, cache, before, "m-legacy-chat"); err != nil || sel != nil {
		t.Fatalf("legacy chat without probed_at must miss cachedSelection to re-probe, got %+v", sel)
	}

	// At TTL: chat and chat-noreason (including legacy rows without ProbedAt) are
	// marked staleFallback (still kept in cachedRows for offline fallback and
	// other-model ensureConfig, while cachedSelection returns nil so selecting
	// them triggers a re-probe).
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL) })
	got := cachedRows(base, cache)
	if len(got) != 5 {
		t.Fatalf("at TTL want all 5 rows loaded (3 marked staleFallback), got %+v", got)
	}
	stale := map[string]bool{}
	for _, r := range got {
		stale[r.Model] = r.origin == expiredFallback
	}
	if !stale["m-chat"] || !stale["m-chat-nr"] || !stale["m-legacy-chat"] {
		t.Fatalf("expected chat rows marked staleFallback: %+v", stale)
	}
	if stale["m-anthropic"] || stale["m-responses"] {
		t.Fatalf("unexpected staleFallback on non-expiring rows: %+v", stale)
	}
	if sel, err := cachedSelection(base, cache, got, "m-chat"); err != nil || sel != nil {
		t.Fatalf("expired m-chat must miss cachedSelection to force re-probe, got %+v", sel)
	}
	if sel, err := cachedSelection(base, cache, got, "m-anthropic"); err != nil || len(sel) != 5 {
		t.Fatalf("selecting m-anthropic must keep m-chat in active rows, got %+v", sel)
	}
}

func TestStaleFallbackSurvivesOtherModelClassifyAndOfflineOutage(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache.json")
	const base = "https://gw.example"
	t0 := time.Unix(1_800_000_000, 0)
	swap(t, &nowFn, func() time.Time { return t0 })
	if err := writeCache(cache, base, []Row{
		{Model: "m1-chat", Dialect: "chat", Status: 200, ProbedAt: t0.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL) })

	// 1. Classifying a second model m2 must keep m1-chat in both returned rows and cache.
	probed := []string{}
	ctx := withProbeHooks(context.Background(), probeHooks{
		dialectAuto: func(_ context.Context, _, _, m string) (string, string, int) { return "unusable", "", 0 },
		dialectOf: func(_ context.Context, _, _, m string, _ bool) (string, string, int) {
			probed = append(probed, m)
			return "anthropic", "", 200
		},
	})
	rows, err := classifyCtx(ctx, base, "k", cache, "m2-new", true)
	if err != nil {
		t.Fatalf("classify m2-new: %v", err)
	}
	if len(probed) != 1 || probed[0] != "m2-new" {
		t.Fatalf("expected only m2-new probed, got %v", probed)
	}
	seen := map[string]string{}
	for _, r := range rows {
		seen[r.Model] = r.Dialect
	}
	if seen["m1-chat"] != "chat" || seen["m2-new"] != "anthropic" {
		t.Fatalf("m1-chat was evicted while classifying m2-new: %+v", seen)
	}
	if len(cachedRows(base, cache)) != 2 {
		t.Fatalf("m1-chat was dropped from cache on m2-new write: %+v", cachedRows(base, cache))
	}

	// 2. Directly selecting m1-chat re-probes and upgrades it.
	rows, err = classifyCtx(ctx, base, "k", cache, "m1-chat", true)
	if err != nil {
		t.Fatalf("re-classify m1-chat: %v", err)
	}
	for _, r := range rows {
		if r.Model == "m1-chat" && r.Dialect != "anthropic" {
			t.Fatalf("expected m1-chat upgraded to anthropic, got %+v", r)
		}
	}

	// 3. Offline /v1/models outage after TTL still falls back to stale chat cache.
	cache2 := filepath.Join(t.TempDir(), "cache2.json")
	if err := writeCache(cache2, base, []Row{
		{Model: "only-chat", Dialect: "chat", Status: 200, ProbedAt: t0.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	offlineCtx := withProbeHooks(context.Background(), probeHooks{
		inventory: func(_ context.Context, _, _ string, _ *http.Client) ([]any, []string, error) {
			return nil, nil, os.ErrDeadlineExceeded
		},
	})
	fallbackRows, err := classifyCtx(offlineCtx, base, "k", cache2, "", true)
	if err != nil || len(fallbackRows) != 1 || fallbackRows[0].Model != "only-chat" {
		t.Fatalf("offline fallback should keep expired chat row: rows=%+v err=%v", fallbackRows, err)
	}
}

func TestMergeActiveRowsPreservesProvisionalModelAcrossEnsureConfig(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "config.json")
	initial := []Row{{Model: "m1-prov", Dialect: "chat", Status: 0, origin: provisionalProbe}}
	if err := writeActiveRows(conf, initial); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(activeRowsFile(conf))
	if err != nil {
		t.Fatal(err)
	}
	fresh := []Row{
		{Model: "m1-prov", Dialect: "anthropic", Status: 200},
		{Model: "m2-new", Dialect: "anthropic", Status: 200},
	}
	// Preparing m2-new must keep m1-prov on its live chat dialect (never flip
	// another active model's dialect mid-session).
	merged := mergeActiveRows(fresh, parseActiveRows(raw), "m2-new")
	if len(merged) != 2 {
		t.Fatalf("expected provisional m1-prov preserved alongside m2-new, got %+v", merged)
	}
	for _, r := range merged {
		if r.Model == "m1-prov" && r.Dialect != "chat" {
			t.Fatalf("preparing m2-new must not flip active m1-prov dialect: %+v", merged)
		}
	}
	// When m1-prov itself is the required model, the fresh classification wins.
	upgraded := mergeActiveRows([]Row{{Model: "m1-prov", Dialect: "anthropic", Status: 200}}, parseActiveRows(raw), "m1-prov")
	if len(upgraded) != 1 || upgraded[0].Dialect != "anthropic" {
		t.Fatalf("fresh classification must override active sidecar row for required model: %+v", upgraded)
	}
	for _, failed := range []Row{{Model: "m1-prov", Dialect: "unusable", Status: 404}, {Model: "m1-prov", Dialect: "responses", origin: provisionalProbe}} {
		kept := mergeActiveRows([]Row{failed}, parseActiveRows(raw), failed.Model)
		if len(kept) != 1 || kept[0].Dialect != "chat" {
			t.Errorf("failed refresh %+v replaced the active model: %+v", failed, kept)
		}
	}
}

func TestStaleFallbackUpgradeFailurePreservesWorkingRow(t *testing.T) {
	const base = "https://gw.example"
	t0 := time.Unix(1_800_000_000, 0)
	swap(t, &nowFn, func() time.Time { return t0 })

	// 1. No-model --auto launch on a gateway declaring no supported_endpoints:
	// stale chat row must survive (not wiped by noInference).
	cache1 := filepath.Join(t.TempDir(), "cache1.json")
	if err := writeCache(cache1, base, []Row{
		{Model: "chat-only", Dialect: "chat", Status: 200, ProbedAt: t0.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL) })
	ctx1 := withProbeHooks(context.Background(), probeHooks{
		inventory: func(_ context.Context, _, _ string, _ *http.Client) ([]any, []string, error) {
			return []any{map[string]any{"id": "chat-only"}}, []string{"chat-only"}, nil
		},
	})
	rows, err := classifyCtx(ctx1, base, "k", cache1, "", true)
	if err != nil || len(rows) != 1 || rows[0].Dialect != "chat" {
		t.Fatalf("no-model auto launch wiped stale chat row: rows=%+v err=%v", rows, err)
	}
	if got := cachedRows(base, cache1); len(got) != 1 || got[0].Dialect != "chat" {
		t.Fatalf("cache lost stale chat row after no-model auto launch: %+v", got)
	}

	// 2. Direct selection of stale chat row hits transient 503 on re-probe:
	// must keep serving and caching the working stale row instead of dying.
	ctx2 := withProbeHooks(context.Background(), probeHooks{
		dialectAuto: func(_ context.Context, _, _, _ string) (string, string, int) { return "unusable", "", 0 },
		dialectOf: func(_ context.Context, _, _, _ string, _ bool) (string, string, int) {
			return "unusable", "503 overloaded", 503
		},
	})
	rows2, err := classifyCtx(ctx2, base, "k", cache1, "chat-only", true)
	if err != nil || len(rows2) != 1 || rows2[0].Dialect != "chat" {
		t.Fatalf("transient 503 on stale re-probe must preserve working chat row: rows=%+v err=%v", rows2, err)
	}
	if got := cachedRows(base, cache1); len(got) != 1 || got[0].Dialect != "chat" {
		t.Fatalf("cache lost stale chat row after transient re-probe failure: %+v", got)
	}
}

func TestStaleFallbackPreservesChatNoReasonCapAndHandles403PlusTransportZero(t *testing.T) {
	const base = "https://gw.example"
	t0 := time.Unix(1_800_000_000, 0)
	swap(t, &nowFn, func() time.Time { return t0 })

	capVal := 4096
	cache := filepath.Join(t.TempDir(), "cache.json")
	if err := writeCache(cache, base, []Row{
		{Model: "m-nr", Dialect: "chat-noreason", Status: 200, Cap: &capVal, ProbedAt: t0.Unix()},
	}); err != nil {
		t.Fatal(err)
	}

	// Advance past fallbackTTL.
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL) })

	// 1. Metadata declaring only /v1/chat/completions must NOT overwrite chat-noreason or drop Cap
	// (neither in no-model sweep nor in selected-model --auto).
	ctxInv := withProbeHooks(context.Background(), probeHooks{
		inventory: func(_ context.Context, _, _ string, _ *http.Client) ([]any, []string, error) {
			return []any{map[string]any{
				"id":                  "m-nr",
				"supported_endpoints": []any{"/v1/chat/completions"},
			}}, []string{"m-nr"}, nil
		},
	})
	rowsSweep, err := classifyCtx(ctxInv, base, "k", cache, "", true)
	if err != nil || len(rowsSweep) != 1 || rowsSweep[0].Dialect != "chat-noreason" || rowsSweep[0].Cap == nil || *rowsSweep[0].Cap != 4096 {
		t.Fatalf("no-model sweep clobbered chat-noreason/Cap: rows=%+v err=%v", rowsSweep, err)
	}
	rowsSel, err := classifyCtx(ctxInv, base, "k", cache, "m-nr", true)
	if err != nil || len(rowsSel) != 1 || rowsSel[0].Dialect != "chat-noreason" || rowsSel[0].Cap == nil || *rowsSel[0].Cap != 4096 {
		t.Fatalf("selected-model --auto clobbered chat-noreason/Cap: rows=%+v err=%v", rowsSel, err)
	}

	// 2. OpenAI-only gateway: /v1/messages returns 403, /v1/responses returns 404,
	// /v1/chat/completions hits transient transport error (status 0).
	// dialectOf must return status 0 (not 403) so staleFallback is preserved instead of
	// aborting launch with a false "API key rejected (HTTP 403)".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/messages":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"anthropic endpoint forbidden"}`))
		case "/v1/responses":
			w.WriteHeader(http.StatusNotFound)
		default:
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	d, _, st := dialectOf(context.Background(), srv.URL, "k", "m-nr", true)
	if d != "unusable" || st != 0 {
		t.Fatalf("expected (unusable, 0) for /v1/messages 403 + /v1/chat/completions transport 0, got (%q, %d)", d, st)
	}

	// 3. TranslatorVerdict upgrades staleFallback (and clears stale Cap) when /v1/models
	// declares /v1/messages, and CachedRoute returns "" for staleFallback rows.
	profDir := t.TempDir()
	cp := cachePath(profDir, base)
	if err := writeCache(cp, base, []Row{
		{Model: "m-nr", Dialect: "chat", Status: 200, Cap: &capVal, ProbedAt: t0.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	if got := CachedRoute(base, profDir, "m-nr"); got != "" {
		t.Fatalf("CachedRoute must return empty for staleFallback row, got %q", got)
	}
	rawModels := `{"data":[{"id":"m-nr","supported_endpoints":["/v1/messages"]}]}`
	need, known := TranslatorVerdict(base, profDir, "m-nr", rawModels)
	if !known || need {
		t.Fatalf("TranslatorVerdict should upgrade staleFallback via declared /v1/messages and drop stale Cap: need=%v known=%v", need, known)
	}

	// 4. Non-auto re-probe that runs outputCap and finds no cap (nil) must clear stale Cap.
	cacheManual := filepath.Join(t.TempDir(), "cache-manual.json")
	if err := writeCache(cacheManual, base, []Row{
		{Model: "m-nr", Dialect: "chat", Status: 200, Cap: &capVal, ProbedAt: t0.Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	ctxManual := withProbeHooks(context.Background(), probeHooks{
		dialectOf: func(_ context.Context, _, _, _ string, _ bool) (string, string, int) { return "chat", "probed", 200 },
		outputCap: func(_ context.Context, _, _, _, _ string) *int { return nil },
	})
	rowsManual, err := classifyCtx(ctxManual, base, "k", cacheManual, "m-nr", false)
	if err != nil || len(rowsManual) != 1 || rowsManual[0].Cap != nil {
		t.Fatalf("manual non-auto re-probe with nil outputCap must clear stale Cap: rows=%+v err=%v", rowsManual, err)
	}
}
