package agentproxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBudgetGateBlocksOverCapAndReloadsLive(t *testing.T) {
	confDir := t.TempDir()
	confPath := filepath.Join(confDir, "capped.conf")
	if err := os.WriteFile(confPath, []byte("type=token\nmonthly_budget_usd=500\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	defer upstream.Close()
	origin, _ := url.Parse(upstream.URL)

	var diskUSD float64 = 500.50
	gate := &BudgetGate{
		ConfDir:   confDir,
		ReadLimit: readConfBudget,
		ReadSpend: func(string) (float64, error) { return diskUSD, nil },
		Now:       func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) },
	}
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{
		Dir:     t.TempDir(),
		Origin:  origin,
		Profile: "capped",
		ConfDir: confDir,
		Budget:  gate,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	base := fmt.Sprintf("http://127.0.0.1:%d", p.Port())

	// 1. Over-cap inference request is blocked with 429 + x-should-retry: false; upstream is never hit.
	resp, err := http.Post(base+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-opus-5-5"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("x-should-retry") != "false" {
		t.Fatalf("x-should-retry = %q, want false", resp.Header.Get("x-should-retry"))
	}
	if !strings.Contains(string(body), "monthly budget cap reached") || !strings.Contains(string(body), "rate_limit_error") {
		t.Fatalf("unexpected error body: %s", body)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("upstream hit %d times while over cap", upstreamHits.Load())
	}

	// 2. Non-inference endpoints still pass through.
	resp2, err := http.Get(base + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || upstreamHits.Load() != 1 {
		t.Fatalf("non-inference request status=%d hits=%d", resp2.StatusCode, upstreamHits.Load())
	}

	// 3. Raising monthly_budget_usd in .conf unblocks the very next /v1/messages live.
	if err := os.WriteFile(confPath, []byte("type=token\nmonthly_budget_usd=600\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp3, err := http.Post(base+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-opus-5-5"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK || upstreamHits.Load() != 2 {
		t.Fatalf("after raising cap: status=%d hits=%d", resp3.StatusCode, upstreamHits.Load())
	}
}

func TestBudgetGateAccumulatesSSEMidTurnAndReconcilesDiskCatchup(t *testing.T) {
	confDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(confDir, "acct.conf"), []byte("type=token\nmonthly_budget_usd=10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ssePayload := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-fable-5-2","usage":{"input_tokens":1000,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1}}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","usage":{"output_tokens":500}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")

	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(ssePayload))
	}))
	defer upstream.Close()
	origin, _ := url.Parse(upstream.URL)

	var diskUSD float64 = 6.0
	gate := &BudgetGate{
		ConfDir:   confDir,
		ReadLimit: readConfBudget,
		ReadSpend: func(string) (float64, error) { return diskUSD, nil },
		Estimate: func(model string, in, cr, cw, out int64) (float64, bool) {
			if model == "claude-fable-5-2" && in == 1000 && out == 500 {
				return 4.5, true
			}
			return 0, false
		},
		Now: func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) },
	}
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{Dir: t.TempDir(), Origin: origin, Profile: "acct", ConfDir: confDir, Budget: gate})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	base := fmt.Sprintf("http://127.0.0.1:%d", p.Port())

	// Request 1: $6.00 < $10.00 -> allowed, SSE response adds $4.50 pending ($10.50 total).
	r1, err := http.Post(base+"/v1/messages", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	gotBody, _ := io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK || string(gotBody) != ssePayload {
		t.Fatalf("r1 status=%d body mismatch", r1.StatusCode)
	}

	// Request 2 (same turn, before Stop hook flushes disk): $6.00 + $4.50 = $10.50 >= $10.00 -> blocked!
	r2, err := http.Post(base+"/v1/messages", "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusTooManyRequests || hits.Load() != 1 {
		t.Fatalf("r2 status=%d hits=%d, want 429 and 1 upstream hit", r2.StatusCode, hits.Load())
	}

	// Stop hook flushes the $4.50 receipt to disk (diskUSD -> 10.50). Cap raised to $12 -> must NOT double-count ($10.50 + $4.50 = $15)!
	diskUSD = 10.50
	if err := os.WriteFile(filepath.Join(confDir, "acct.conf"), []byte("type=token\nmonthly_budget_usd=12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lim, spent, exceeded, err := gate.Check("acct")
	if err != nil || exceeded || lim != 12 || spent != 10.50 {
		t.Fatalf("reconciled check: lim=%v spent=%v exceeded=%v err=%v, want lim=12 spent=10.50 exceeded=false", lim, spent, exceeded, err)
	}
	var bodyCheck map[string]any
	_ = json.Unmarshal([]byte(`{}`), &bodyCheck)
}
