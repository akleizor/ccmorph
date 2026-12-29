package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/akleizor/ccmorph/agyadapter"
)

// listingTransport is the counting fake backend for #598, at the same HTTP
// transport seam the package's other stand-in gateways use: it answers
// /v1/models with the ids it holds, each declaring chat, and counts every GET
// of it. A sweep that re-fetches the listing per fresh model shows up here as
// more than one GET, with no socket involved.
type listingTransport struct {
	ids []string

	mu    sync.Mutex
	gets  int
	calls []string
}

var classifyFallback error // legacy classification tests share the fallback seam

func (l *listingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	l.mu.Lock()
	l.calls = append(l.calls, r.Method+" "+r.URL.Path)
	listing := r.Method == "GET" && r.URL.Path == "/v1/models"
	if listing {
		l.gets++
	}
	l.mu.Unlock()
	code, body := 404, `{"error":"no route"}`
	if listing {
		rows := make([]any, len(l.ids))
		for i, id := range l.ids {
			rows[i] = map[string]any{"id": id, "supported_endpoints": []any{"/v1/chat/completions"}}
		}
		raw, _ := json.Marshal(map[string]any{"data": rows})
		code, body = 200, string(raw)
	}
	return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Body:   io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: r}, nil
}

func (l *listingTransport) listingGets() (int, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.gets, append([]string(nil), l.calls...)
}

// The auto sweep answers every fresh model from the listing inventory already
// fetched (#598): the listing is one document, so a pass over N uncached models
// must GET it once. Worse, the old pass made N+1 — inventory's GET, then
// dialectAuto's identical fetch per model — which is what shoved a large
// gateway's launch past selectTimeout.
func TestClassifyAutoFetchesTheListingOnceIssue598(t *testing.T) {
	ids := []string{"alpha-1", "beta-2", "gamma-3", "delta-4", "epsilon-5"}
	gw := &listingTransport{ids: ids}
	swap(t, &probeClient, func() *http.Client { return &http.Client{Transport: gw} })
	rows, err := classify("https://gateway", "k", filepath.Join(t.TempDir(), "cache.json"), "", true)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if len(rows) != len(ids) {
		t.Fatalf("classified %d row(s), want %d", len(rows), len(ids))
	}
	for _, r := range rows {
		if r.Dialect != "chat" {
			t.Errorf("%s: dialect %q, want the declared chat", r.Model, r.Dialect)
		}
	}
	if gets, calls := gw.listingGets(); gets != 1 {
		t.Fatalf("GET /v1/models %d times for %d fresh models, want 1 (calls: %v)", gets, len(ids), calls)
	}
}

// A 200 reply that is not a listing — a proxy's error object, a wrapped reply
// whose data is an object — says nothing about what the endpoint serves. The
// auto sweep keeps the verdicts its cache holds, exactly as it does when the
// listing fetch itself fails, instead of reading the broken reply as "serves
// nothing" and leaving the launch with no usable model (#695).
func TestClassifySweepKeepsCachedVerdictsUnderANonListingReply(t *testing.T) {
	for _, body := range []string{`{"error":"upstream down"}`, `{"data":{"id":"m"}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			io.WriteString(w, body)
		}))
		cache := seededCache(t, srv.URL, true, rowJSON(row("chat")))
		rows, err := classify(srv.URL, "k", cache, "", true)
		srv.Close()
		if err != nil {
			t.Fatalf("%s: classify: %v", body, err)
		}
		kept := false
		for _, r := range rows {
			if r.Model == "m" && r.Dialect != "unusable" {
				kept = true
			}
		}
		if !kept {
			t.Errorf("reply %s: the sweep gave servable model m no usable verdict (rows %v), want its cached chat verdict kept", body, rows)
		}
		if cached := cachedRows(srv.URL, cache); len(cached) != 1 || cached[0].Dialect != "chat" {
			t.Errorf("reply %s: cache after the sweep %v, want m kept as chat", body, cached)
		}
	}
}

type handlerTransport struct {
	h     http.Handler
	mu    sync.Mutex
	posts int
}

func (ht *handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
		ht.mu.Lock()
		ht.posts++
		ht.mu.Unlock()
	}
	rec := httptest.NewRecorder()
	ht.h.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

func (ht *handlerTransport) postCount() int {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	return ht.posts
}

// TestClassifyAutoAgyUsesDeclaredEndpointWithoutInference pins #1233: every row
// of the agy bridge's /v1/models listing declares supported_endpoints=["/v1/messages"],
// so launch classification (both with a picked model and with no model) answers
// dialect="anthropic" from metadata with zero POST /v1/messages agent turns.
func TestClassifyAutoAgyUsesDeclaredEndpointWithoutInference(t *testing.T) {
	const missingEndpointsHint = "a row without supported_endpoints makes auto classify spend a real agy agent turn (dying at the 30s launch abort) or mark models unusable (fix: declare /v1/messages on every row)"

	dir := t.TempDir()
	turnsFile := filepath.Join(dir, "turns")
	fake := filepath.Join(dir, "agy")
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"models)\n" +
		"  printf 'Fetching available models...\\n'\n" +
		"  printf 'gemini-4-carbon-low\\tGemini 4 Carbon (Low)\\n'\n" +
		"  printf 'claude-sonnet-5-5-high\\tClaude Sonnet 5.5 (High)\\n'\n" +
		"  ;;\n" +
		"*)\n" +
		"  printf 'turn\\n' >> '" + turnsFile + "'\n" +
		"  cat > /dev/null\n" +
		"  printf '%s\\n' '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"OK\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}'\n" +
		"  ;;\n" +
		"esac\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ht := &handlerTransport{h: agyadapter.NewServer(fake).Handler()}
	swap(t, &probeClient, func() *http.Client { return &http.Client{Transport: ht} })

	// 1) Picked model launch.
	rows, err := classify("http://agy.local", "", filepath.Join(dir, "cache-picked.json"), "gemini-4-carbon-low", true)
	if err != nil {
		t.Fatalf("classify picked model: %v", err)
	}
	var gotPicked string
	for _, r := range rows {
		if r.Model == "gemini-4-carbon-low" {
			gotPicked = r.Dialect
		}
	}
	if gotPicked != "anthropic" {
		t.Fatalf("picked model dialect = %q, want anthropic (rows=%+v)", gotPicked, rows)
	}

	// 2) No-model launch: every listed model must classify anthropic, not unusable.
	rows, err = classify("http://agy.local", "", filepath.Join(dir, "cache-all.json"), "", true)
	if err != nil {
		t.Fatalf("classify no-model: %v", err)
	}
	// Two suffixed rows from `agy models` plus their two bare base rows.
	if len(rows) != 4 {
		t.Fatalf("no-model classified %d rows, want 4: %+v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Dialect != "anthropic" {
			t.Fatalf("no-model %s dialect = %q, want anthropic: %s", r.Model, r.Dialect, missingEndpointsHint)
		}
	}

	if posts := ht.postCount(); posts != 0 {
		t.Fatalf("classify sent %d POST /v1/messages request(s), want 0: %s", posts, missingEndpointsHint)
	}
	if raw, err := os.ReadFile(turnsFile); err == nil && len(raw) > 0 {
		t.Fatalf("fake agy ran %d turn(s) during classify, want 0: %s", strings.Count(string(raw), "\n"), missingEndpointsHint)
	}
}

func TestClassifyDeduplicatesDuplicateListingModels(t *testing.T) {
	var mu sync.Mutex
	probes := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"m-dup"},{"id":"m-dup"},{"id":"m-one"}]}`)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		probes[body.Model]++
		mu.Unlock()
		if r.URL.Path == "/v1/messages" {
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	rows, err := classify(srv.URL, "k", filepath.Join(t.TempDir(), "cache.json"), "", false)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if len(rows) != 2 || rows[0].Model != "m-dup" || rows[1].Model != "m-one" {
		t.Fatalf("rows = %+v, want exactly [m-dup, m-one]", rows)
	}
	mu.Lock()
	defer mu.Unlock()
	if probes["m-dup"] == 0 || probes["m-dup"] != probes["m-one"] {
		t.Fatalf("probe counts = %v, want m-dup probed once like m-one", probes)
	}
}

// classify returns every model's row with the real probes, hitting the ones
// never seen on this endpoint. A selected-model launch takes the cached fast
// path before touching inventory or the lock. The whole load-probe-write is
// serialized on a per-cache lock, which is an optimisation and never a
// precondition: if it cannot be opened the work is done unlocked, because
// losing the launch costs the session. classifyWith is the same pass on a
// prober whose probes a test has stood in for.
func classify(base, key, cache, required string, auto bool) ([]Row, error) {
	return classifyCtx(context.Background(), base, key, cache, required, auto)
}

func classifyCtx(ctx context.Context, base, key, cache, required string, auto bool) ([]Row, error) {
	return classifyContext(ctx, base, key, cache, required, auto, nil, &classifyFallback)
}

func (p *prober) classifyWith(ctx context.Context, base, key, cache, required string, auto bool) ([]Row, error) {
	return p.classifyContext(ctx, base, key, cache, required, auto, nil, &classifyFallback)
}
