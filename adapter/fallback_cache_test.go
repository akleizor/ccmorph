package adapter

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDialectOfMarksFallbackProvisionalAfterTransportFailure(t *testing.T) {
	swap(t, &post, func(u string, _ map[string]any, _ map[string]string) (int, string) {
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
	})

	dialect, _, status := dialectOf("https://gw.example", "k", "gemini-4-carbon", true)
	if dialect != "chat" || status != 0 {
		t.Fatalf("got (%q, %d), want (chat, 0) so transport failure on /v1/messages is not permanently cached", dialect, status)
	}
}

func TestClassifyDoesNotCacheProvisionalFallback(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache.json")
	const base = "https://gw.example"
	calls := 0
	swap(t, &inventoryFn, func(_, _ string, _ *http.Client) ([]any, []string, error) {
		return []any{map[string]any{"id": "gemini-4-carbon"}}, []string{"gemini-4-carbon"}, nil
	})
	swap(t, &dialectOfFn, func(_, _, _ string, _ bool) (string, string, int) {
		calls++
		if calls == 1 {
			return "chat", "", 0 // provisional after transport failure on /v1/messages
		}
		return "anthropic", "", 200
	})
	swap(t, &outputCapFn, func(_, _, _, _ string) *int { return nil })
	swap(t, &reasonsFn, func(_, _, _ string) bool { return false })
	swap(t, &recyclesFn, func(_, _, _ string) bool { return false })

	rows1, err := classify(base, "k", cache, "gemini-4-carbon", true)
	if err != nil || len(rows1) != 1 || rows1[0].Dialect != "chat" {
		t.Fatalf("first launch should still serve provisional chat: %+v err=%v", rows1, err)
	}
	if cached := cachedRows(base, cache); len(cached) != 0 {
		t.Fatalf("provisional fallback must not be cached: %+v", cached)
	}
	rows2, err := classify(base, "k", cache, "gemini-4-carbon", true)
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
		{Model: "m-legacy-chat", Dialect: "chat", Status: 200}, // no probed_at: stays compatible
	}); err != nil {
		t.Fatal(err)
	}

	// Just before TTL: all 5 rows stay cached.
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL - time.Second) })
	if got := cachedRows(base, cache); len(got) != 5 {
		t.Fatalf("before TTL want 5 rows, got %d", len(got))
	}

	// At TTL: chat and chat-noreason with ProbedAt are marked staleFallback
	// (still kept in cachedRows for offline fallback and other-model ensureConfig,
	// while cachedSelection returns nil so selecting them triggers a re-probe).
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL) })
	got := cachedRows(base, cache)
	if len(got) != 5 {
		t.Fatalf("at TTL want all 5 rows loaded (2 marked staleFallback), got %+v", got)
	}
	stale := map[string]bool{}
	for _, r := range got {
		stale[r.Model] = r.staleFallback
	}
	if !stale["m-chat"] || !stale["m-chat-nr"] {
		t.Fatalf("expected m-chat and m-chat-nr marked staleFallback: %+v", stale)
	}
	if stale["m-anthropic"] || stale["m-responses"] || stale["m-legacy-chat"] {
		t.Fatalf("unexpected staleFallback on non-expiring rows: %+v", stale)
	}
	if sel := cachedSelection(base, cache, got, "m-chat"); sel != nil {
		t.Fatalf("expired m-chat must miss cachedSelection to force re-probe, got %+v", sel)
	}
	if sel := cachedSelection(base, cache, got, "m-anthropic"); len(sel) != 5 {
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
	swap(t, &dialectAutoFn, func(_, _, m string) (string, string, int) { return "unusable", "", 0 })
	swap(t, &dialectOfFn, func(_, _, m string, _ bool) (string, string, int) {
		probed = append(probed, m)
		return "anthropic", "", 200
	})
	rows, err := classify(base, "k", cache, "m2-new", true)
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
	rows, err = classify(base, "k", cache, "m1-chat", true)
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
	swap(t, &inventoryFn, func(_, _ string, _ *http.Client) ([]any, []string, error) {
		return nil, nil, os.ErrDeadlineExceeded
	})
	fallbackRows, err := classify(base, "k", cache2, "", true)
	if err != nil || len(fallbackRows) != 1 || fallbackRows[0].Model != "only-chat" {
		t.Fatalf("offline fallback should keep expired chat row: rows=%+v err=%v", fallbackRows, err)
	}
}

func TestMergeActiveRowsPreservesProvisionalModelAcrossEnsureConfig(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "config.yaml")
	initial := []Row{{Model: "m1-prov", Dialect: "chat", Status: 0, provisional: true}}
	if err := writeActiveRows(conf, initial); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(activeRowsFile(conf))
	if err != nil {
		t.Fatal(err)
	}
	fresh := []Row{{Model: "m2-new", Dialect: "anthropic", Status: 200}}
	merged := mergeActiveRows(fresh, parseActiveRows(raw))
	if len(merged) != 2 {
		t.Fatalf("expected provisional m1-prov preserved alongside m2-new, got %+v", merged)
	}
	// If m1-prov is now freshly classified as anthropic, the fresh row wins.
	upgraded := mergeActiveRows([]Row{{Model: "m1-prov", Dialect: "anthropic", Status: 200}}, parseActiveRows(raw))
	if len(upgraded) != 1 || upgraded[0].Dialect != "anthropic" {
		t.Fatalf("fresh classification must override active sidecar row: %+v", upgraded)
	}
}
