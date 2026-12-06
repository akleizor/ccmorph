package adapter

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/akleizor/ccmorph/agyadapter"
)

// fakeAgyCountingTurns is the GH-1233 stand-in `agy`: `models` answers the way
// the real CLI does (a progress line, then tab-separated rows), and every `-p`
// turn appends one line to the turns file. On an agy route one POST of
// /v1/messages IS one agy -p agent turn — real quota spent — so counting turns
// here counts the exact thing the launch's 30 s abort kills mid-run.
func fakeAgyCountingTurns(t *testing.T) (agy, turns string) {
	t.Helper()
	dir := t.TempDir()
	turns = filepath.Join(dir, "turns")
	agy = filepath.Join(dir, "agy")
	script := fmt.Sprintf(`case "$1" in
models) printf 'Fetching available models...\n'
	printf 'gemini-4-carbon-low\tGemini 4 Carbon (Low)\n'
	printf 'claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n';;
*) printf 'turn\n' >> '%s'
	printf '%%s' '{"conversation_id":"c1","status":"SUCCESS","response":"OK","usage":{"input_tokens":10,"output_tokens":2}}';;
esac
`, turns)
	if err := os.WriteFile(agy, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return agy, turns
}

func turnCount(t *testing.T, turns string) int {
	t.Helper()
	raw, err := os.ReadFile(turns)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "turn")
}

// postCounter wraps the real agyadapter handler and counts every POST
// /v1/messages, so a classification that reaches for inference shows up
// without touching agy at all.
type postCounter struct {
	mu    sync.Mutex
	posts int
}

func (c *postCounter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
			c.mu.Lock()
			c.posts++
			c.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (c *postCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.posts
}

// GH-1233: a provider=agy launch with a picked model must reach serve with
// dialect anthropic and zero POSTs of /v1/messages during classification. A
// listing row that declares no supported_endpoints answers "unusable" to the
// auto pass, whose only next step is the inference probe — one POST, which on
// this bridge is a full agy -p agent run the 30 s launch abort kills every
// launch. Every row therefore declares /v1/messages, the one path the bridge
// serves, so declaredVerdict answers without inference.
func TestClassifyAutoOnAgyListingSpendsNoAgentTurn(t *testing.T) {
	agy, turns := fakeAgyCountingTurns(t)
	posts := &postCounter{}
	const key = "bridge-key"
	srv := httptest.NewServer(posts.wrap((&agyadapter.Server{Agy: agy, Key: key}).Handler()))
	defer srv.Close()

	res, err := srv.Client().Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("listing without a key: HTTP %d, want 401", res.StatusCode)
	}

	rows, err := classify(srv.URL, key, filepath.Join(t.TempDir(), "cache.json"), "gemini-4-carbon-low", true)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if n, p := turnCount(t, turns), posts.count(); n != 0 || p != 0 {
		t.Fatalf("classification ran %d agy agent turn(s) and %d POST /v1/messages for the picked model, want 0 of each: an agy listing row without supported_endpoints is answered 'unusable' by the auto pass, whose fallback inference probe runs one real agent turn (POST /v1/messages = agy -p), and the 30 s launch abort (adapter.selectTimeout) kills every launch while that turn is still running; the fix: every agy listing row must declare supported_endpoints [\"/v1/messages\"] so the auto pass answers 'declared supported_endpoints' from the listing", n, p)
	}
	var row *Row
	for i := range rows {
		if rows[i].Model == "gemini-4-carbon-low" {
			row = &rows[i]
		}
	}
	if row == nil {
		t.Fatalf("classify returned no row for the picked model: %v", rows)
	}
	if row.Dialect != "anthropic" {
		t.Fatalf("dialect of %s = %q, want anthropic", row.Model, row.Dialect)
	}
	if row.Note != "declared supported_endpoints" {
		t.Fatalf("verdict note = %q, want the auto pass answered from the listing's declaration", row.Note)
	}
	// The exact gate serve applies before fronting a session: the picked row
	// must be in the usable set, as anthropic (a native fast path).
	usable, native, _ := usableNative(rows)
	if len(usable) != 1 || usable[0].Model != "gemini-4-carbon-low" || !native {
		t.Fatalf("usable set at serve = %+v (native %t), want the picked anthropic row native", usable, native)
	}
}

// GH-1233, the no-model launch shape: with rows declaring nothing, every agy
// model reads "unusable", usableNative returns nothing, and serve dies
// "no usable models on this endpoint; refusing to start". With the rows
// declaring /v1/messages the sweep classifies every model from the listing —
// still with zero inference POSTs and zero agent turns — and the launch starts.
func TestClassifyNoModelOnAgyListingYieldsUsableModels(t *testing.T) {
	agy, turns := fakeAgyCountingTurns(t)
	posts := &postCounter{}
	srv := httptest.NewServer(posts.wrap((&agyadapter.Server{Agy: agy}).Handler()))
	defer srv.Close()

	rows, err := classify(srv.URL, "", filepath.Join(t.TempDir(), "cache.json"), "", true)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("classified %d row(s), want the 2 listed models: %v", len(rows), rows)
	}
	for _, r := range rows {
		if r.Dialect != "anthropic" {
			t.Fatalf("model %s: dialect %q, want anthropic declared by the listing", r.Model, r.Dialect)
		}
	}
	usable, _, _ := usableNative(rows)
	if len(usable) != len(rows) {
		t.Fatalf("serve can use %d of %d agy models (zero means 'no usable models on this endpoint'); every listing row must declare supported_endpoints [\"/v1/messages\"]: %v", len(usable), len(rows), rows)
	}
	if n, p := turnCount(t, turns), posts.count(); n != 0 || p != 0 {
		t.Fatalf("no-model sweep ran %d agy agent turn(s) and %d POST /v1/messages, want 0 of each: the auto sweep answers fresh models from the listing only", n, p)
	}
}
