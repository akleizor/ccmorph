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

	"github.com/akleizor/ccmorph/shim"
	"github.com/akleizor/ccmorph/util/budget"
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

func TestBudgetGateChecksPlainPositiveDecimals(t *testing.T) {
	confDir := t.TempDir()
	for _, tc := range []struct {
		raw   string
		limit float64
	}{
		{"1e3", 0}, {"+5", 0}, {"1_0", 0}, {"0", 0}, {"0.0", 0}, {"-1", 0}, {"NaN", 0}, {"Inf", 0},
		{"5", 5}, {"12.50", 12.5}, {"0.25", 0.25},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			conf := []byte("type=token\nmonthly_budget_usd=" + tc.raw + "\n")
			if err := os.WriteFile(filepath.Join(confDir, "capped.conf"), conf, 0o600); err != nil {
				t.Fatal(err)
			}
			gate := &BudgetGate{ConfDir: confDir, ReadSpend: func(string) (float64, error) { return 0, nil }}
			limit, _, exceeded, err := gate.Check("capped")
			invalid := tc.limit == 0
			if limit != tc.limit || exceeded != invalid || (err != nil) != invalid {
				t.Fatalf("limit=%v exceeded=%v err=%v; want limit=%v exceeded=%v and error=%v", limit, exceeded, err, tc.limit, invalid, invalid)
			}
		})
	}
}

func TestBudgetGateBlocksInferenceWhenFirstConfigReadFails(t *testing.T) {
	confDir := t.TempDir()
	path := filepath.Join(confDir, "capped.conf")
	if err := os.WriteFile(path, []byte("monthly_budget_usd =5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	origin, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{Dir: t.TempDir(), Profile: "capped", Origin: origin, ConfDir: confDir})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/v1/messages", p.Port())
	resp, err := http.Post(endpoint, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusServiceUnavailable || hits.Load() != 0 || !bytes.Contains(body, []byte("cannot verify the monthly budget")) {
		t.Fatalf("status=%d hits=%d body=%s err=%v; want 503 and no upstream calls", resp.StatusCode, hits.Load(), body, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	resp, err = http.Post(endpoint, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("missing config: status=%d hits=%d, want one successful upstream call", resp.StatusCode, hits.Load())
	}
}

func TestBudgetGateRetainsLastGoodCapOnReloadError(t *testing.T) {
	for _, tc := range []struct {
		name, conf, wantErr string
	}{
		{"duplicate cap", "monthly_budget_usd=5\nmonthly_budget_usd=500\n", "duplicate key"},
		{"whitespace in key", "monthly_budget_usd =5\n", "invalid key"},
		{"invalid cap", "monthly_budget_usd=NaN\n", "positive number"},
		{"empty cap", "monthly_budget_usd=\n", "positive number"},
		{"unreadable conf", "", "permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "capped.conf")
			write := func(conf string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gate := NewBudgetGate(dir)
			gate.ReadSpend = func(string) (float64, error) { return 6, nil }
			write("monthly_budget_usd=5\n")
			if limit, spent, exceeded, err := gate.Check("capped"); limit != 5 || spent != 6 || !exceeded || err != nil {
				t.Fatalf("initial check = (%v, %v, %v, %v), want ($5, $6, true, nil)", limit, spent, exceeded, err)
			}
			if tc.conf != "" {
				write(tc.conf)
			} else {
				if os.Geteuid() == 0 {
					t.Skip("root can read mode 0000 files")
				}
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(path, 0o600); err != nil {
						t.Error(err)
					}
				})
			}
			if limit, spent, exceeded, err := gate.Check("capped"); limit != 5 || spent != 6 || !exceeded || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("failed reload = (%v, %v, %v, %v), want ($5, $6, true, %q)", limit, spent, exceeded, err, tc.wantErr)
			}
			if limit, spent, exceeded, err := NewBudgetGate(dir).Check("capped"); limit != 0 || spent != 0 || !exceeded || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("failed first read = (%v, %v, %v, %v), want no known cap and a refusal with %q", limit, spent, exceeded, err, tc.wantErr)
			}

			// A successful reload without a cap is an intentional removal.
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			write("type=token\n")
			if limit, _, exceeded, err := gate.Check("capped"); limit != 0 || exceeded || err != nil {
				t.Fatalf("removed cap = (%v, %v, %v), want uncapped", limit, exceeded, err)
			}
		})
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

func TestMeteredTicketSettlesAlongsideMonthlyGate(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	dir := filepath.Join(root, "ccmorph")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prices-owned-any.json"), []byte(`{"host":"owned:any","models":{"m":{"input":1,"output":2}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":3}}}

data: {"type":"message_delta","usage":{"output_tokens":1}}

data: {"type":"message_stop"}

`)
	}))
	defer up.Close()
	origin, _ := url.Parse(up.URL)
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gate := NewBudgetGate(t.TempDir())
	gate.ReadLimit = func(string, string) (float64, bool, error) { return 1, true, nil }
	gate.ReadSpend = func(string) (float64, error) { return 0, nil }
	// Full-hold admission (#2292): each 5-micro response is admitted only on
	// the whole 10-micro hold. The 15-micro balance covers two whole holds —
	// settling to 10 then 5 micro left — and the third attempt is denied
	// rather than admitted on a 5-micro partial hold.
	p, err := Start(ca, Options{Dir: t.TempDir(), Origin: origin, Profile: "p", Budget: gate, Ticket: shim.NewLaunchAllowance(&budget.TicketBudget{Remaining: 15, Reserve: 10})})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, want := range []int{200, 200, 402} {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/v1/messages", p.Port()), "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != want || want == 402 && (resp.Header.Get("x-should-retry") != "false" || !bytes.Contains(data, []byte("billing_error"))) {
			t.Fatalf("status=%d body=%s err=%v", resp.StatusCode, data, err)
		}
	}
	if _, spent, _, err := gate.Check("p"); err != nil || spent != 0.00001 || hits.Load() != 2 {
		t.Fatalf("spent=%v hits=%d err=%v", spent, hits.Load(), err)
	}
}

func TestBudgetGateWarmPrimesSpendAndSkipsUncapped(t *testing.T) {
	confDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(confDir, "uncapped.conf"), []byte("type=token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "capped.conf"), []byte("type=token\nmonthly_budget_usd=50\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var failRead atomic.Bool
	gate := &BudgetGate{
		ConfDir:   confDir,
		ReadLimit: readConfBudget,
		ReadSpend: func(string) (float64, error) {
			calls.Add(1)
			if failRead.Load() {
				return 0, fmt.Errorf("usage store busy")
			}
			return 55.0, nil
		},
		Now: func() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) },
	}

	if ch := gate.Warm("uncapped"); ch != nil {
		t.Fatal("Warm(uncapped) returned non-nil channel, want nil")
	}
	if calls.Load() != 0 {
		t.Fatalf("Warm(uncapped) called ReadSpend %d times, want 0", calls.Load())
	}

	ch := gate.Warm("capped")
	if ch == nil {
		t.Fatal("Warm(capped) returned nil channel")
	}
	<-ch
	if calls.Load() != 1 {
		t.Fatalf("Warm(capped) called ReadSpend %d times, want 1", calls.Load())
	}

	// A subsequent transient read error degrades to the primed spend rather than $0.
	failRead.Store(true)
	lim, spent, exceeded, err := gate.Check("capped")
	if err == nil || !exceeded || lim != 50 || spent != 55 {
		t.Fatalf("Check after warm + busy store: lim=%v spent=%v exceeded=%v err=%v", lim, spent, exceeded, err)
	}

	// Start with default budget gate warms capped profiles and waits in Close.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := Start(ca, Options{Dir: t.TempDir(), Profile: "capped", ConfDir: confDir})
	if err != nil {
		t.Fatal(err)
	}
	if p.warmDone == nil {
		p.Close()
		t.Fatal("Start did not launch budget warm-up for capped profile")
	}
	p.Close()
	select {
	case <-p.warmDone:
	default:
		t.Fatal("Close returned before budget warm-up finished")
	}
}
