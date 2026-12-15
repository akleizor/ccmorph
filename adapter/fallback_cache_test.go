package adapter

import (
	"net/http"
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

	// At TTL: chat and chat-noreason with ProbedAt expire; anthropic, responses, and legacy stay.
	swap(t, &nowFn, func() time.Time { return t0.Add(fallbackTTL) })
	got := cachedRows(base, cache)
	if len(got) != 3 {
		t.Fatalf("at TTL want 3 surviving rows, got %+v", got)
	}
	for _, r := range got {
		if r.Model == "m-chat" || r.Model == "m-chat-nr" {
			t.Fatalf("expired fallback row survived TTL: %+v", r)
		}
	}
}
